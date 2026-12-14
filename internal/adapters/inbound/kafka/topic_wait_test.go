package kafka

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	kafkago "github.com/segmentio/kafka-go"

	"github.com/IQVO/customer-payments/internal/application/usecases"
)

// The topic wait (ADR 0010) is a busy loop only in shape: it must exit the
// moment every topic exists, keep retrying while it does not (no upper
// bound), log the wait at most every ~10 s, and turn a cancelled context
// into a clean stop. lazyReader must defer the reader — and so the
// group join, which happens inside kafkago.NewReader — until after the wait.

// probeStub scripts what the broker answers and counts the polls.
type probeStub struct {
	calls  int
	answer func(call int) (map[string]bool, error)
}

func (p *probeStub) probe(_ context.Context, _ []string, _ []string) (map[string]bool, error) {
	p.calls++
	return p.answer(p.calls)
}

// sleepStub records the backoff delays without sleeping.
type sleepStub struct{ delays []time.Duration }

func (s *sleepStub) sleep(_ context.Context, d time.Duration) error {
	s.delays = append(s.delays, d)
	return nil
}

func waitWithProbe(probe func(int) (map[string]bool, error)) (topicWait, *probeStub, *sleepStub) {
	stub := &probeStub{answer: probe}
	s := &sleepStub{}
	return topicWait{
		brokers: []string{"b:9092"}, topics: []string{"t"},
		logger: quietLogger(), probe: stub.probe, sleep: s.sleep, logEvery: time.Hour,
	}, stub, s
}

func TestTopicWaitReturnsOnceEveryTopicExists(t *testing.T) {
	w, probe, sleeps := waitWithProbe(func(int) (map[string]bool, error) {
		return map[string]bool{"t": true}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := w.await(ctx); err != nil {
		t.Fatalf("await = %v, want nil", err)
	}
	if probe.calls != 1 || len(sleeps.delays) != 0 {
		t.Fatalf("calls=%d sleeps=%v, want 1 poll and no sleep", probe.calls, sleeps.delays)
	}
}

func TestTopicWaitRetriesUntilTheTopicAppears(t *testing.T) {
	w, probe, sleeps := waitWithProbe(func(call int) (map[string]bool, error) {
		if call < 4 {
			return nil, nil // missing on the first three polls
		}
		return map[string]bool{"t": true}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := w.await(ctx); err != nil {
		t.Fatalf("await = %v, want nil", err)
	}
	if probe.calls != 4 {
		t.Fatalf("polls = %d, want 4", probe.calls)
	}
	want := []time.Duration{topicWaitInitial, 2 * topicWaitInitial, 4 * topicWaitInitial}
	if len(sleeps.delays) != len(want) {
		t.Fatalf("delays = %v, want %v", sleeps.delays, want)
	}
	for i := range want {
		if sleeps.delays[i] != want[i] {
			t.Fatalf("delay %d = %v, want %v (doubling backoff)", i, sleeps.delays[i], want[i])
		}
	}
}

func TestTopicWaitBackoffIsCapped(t *testing.T) {
	w, _, sleeps := waitWithProbe(func(int) (map[string]bool, error) { return nil, nil })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = w.await(ctx) // never succeeds; the timeout ends it
	if len(sleeps.delays) == 0 {
		t.Fatal("no sleeps recorded")
	}
	for _, d := range sleeps.delays {
		if d > topicWaitMax {
			t.Fatalf("delay %v exceeds the cap %v", d, topicWaitMax)
		}
	}
}

func TestTopicWaitSurvivesProbeErrorsAndExitsCleanOnCancel(t *testing.T) {
	w, probe, _ := waitWithProbe(func(int) (map[string]bool, error) {
		return nil, errors.New("broker unreachable") // e.g. broker down at boot
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := w.await(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await = %v, want the context error (clean exit, never a hard failure)", err)
	}
	if probe.calls < 2 {
		t.Fatalf("polls = %d, want retries despite probe errors", probe.calls)
	}
}

func TestTopicWaitCancelledContextIsACleanStop(t *testing.T) {
	// The sleep is real: the cancellation must cut it short.
	w := topicWait{
		brokers: []string{"b:9092"}, topics: []string{"t"}, logger: quietLogger(),
		probe:    func(context.Context, []string, []string) (map[string]bool, error) { return nil, nil },
		logEvery: time.Hour,
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := w.await(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("await = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("await took %v; cancellation must cut the sleep short", elapsed)
	}
}

func TestTopicWaitLogsTheMissingTopicsAtMostEveryLogEvery(t *testing.T) {
	logs := &bytes.Buffer{}
	w := topicWait{
		brokers: []string{"b:9092"}, topics: []string{"t"}, logger: slog.New(slog.NewTextHandler(logs, nil)),
		probe:    func(context.Context, []string, []string) (map[string]bool, error) { return nil, nil },
		sleep:    func(context.Context, time.Duration) error { return nil },
		logEvery: time.Hour, // one log for the first miss, none after
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_ = w.await(ctx)
	n := strings.Count(logs.String(), "consumed topics do not exist yet")
	if n != 1 {
		t.Fatalf("logged %d times, want exactly 1 (first miss; then at most once per logEvery)", n)
	}
	if !strings.Contains(logs.String(), "missing_topics=[t]") {
		t.Fatalf("log line does not name the missing topic: %s", logs.String())
	}
}

func TestTopicWaitZeroValueIsANoop(t *testing.T) {
	// Struct-literal consumers (every unit test) must not wait.
	w := topicWait{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := w.await(ctx); err != nil {
		t.Fatalf("await = %v, want nil", err)
	}
	if time.Since(start) > 10*time.Millisecond {
		t.Fatal("zero-value wait slept; it must be a no-op")
	}
}

func TestLazyReaderDefersTheReaderAndPrefersTheInjectedOne(t *testing.T) {
	l := &lazyReader{brokers: []string{"b:9092"}, topic: "t", groupID: "g"}
	if err := l.close(nil); err != nil {
		t.Fatalf("close before open = %v, want nil (nothing to release)", err)
	}
	fake := &fakeReader{}
	if got := l.open(fake); got != Reader(fake) {
		t.Fatalf("open(injected) = %T, want the injected reader untouched", got)
	}
	if err := l.close(fake); err != nil || !fake.closed {
		t.Fatalf("close(injected) = %v closed=%v, want the injected reader closed", err, fake.closed)
	}
}

func TestLazyReaderBuildsOneRealReader(t *testing.T) {
	// A real kafkago.Reader for a reachable-looking address would start
	// joining a group in NewReader; the point here is only that open builds
	// exactly one reader and close releases it.
	l := &lazyReader{brokers: []string{"127.0.0.1:1"}, topic: "lazy-reader-itest", groupID: "g"}
	r1 := l.open(nil)
	if r1 == nil {
		t.Fatal("open built no reader")
	}
	if r2 := l.open(nil); r2 != r1 {
		t.Fatal("open built a second reader; it must build exactly one")
	}
	if err := l.close(nil); err != nil {
		t.Fatalf("close = %v, want nil", err)
	}
}

func TestMissingTopicsNamesOnlyTheAbsentOnes(t *testing.T) {
	got := missingTopics([]string{"a", "b"}, map[string]bool{"b": true})
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("missingTopics = %v, want [a]", got)
	}
}

// Every constructor of this package goes through newConsumer: the reader is
// deferred (the group join starts inside kafkago.NewReader) and the wait
// covers the consumer's own topic only.
func TestConsumersDeferTheReaderAndTheGroupJoin(t *testing.T) {
	brokers := []string{"127.0.0.1:1"}
	for _, tc := range []struct {
		c     *Consumer
		topic string
	}{
		{NewCheckoutConsumer(brokers, "group-from-env", usecases.Consumer{}, quietLogger()), CheckoutTopic},
		{NewOrderSourcingConsumer(brokers, "group-from-env", usecases.Consumer{}, quietLogger()), OrderSourcingTopic},
		{NewShippingConsumer(brokers, "group-from-env", usecases.Consumer{}, quietLogger()), ShippingAndTrackingTopic},
	} {
		// ADR 0010: the constructor must not build the reader; Run does, after the wait.
		if tc.c.Reader != nil {
			t.Fatalf("%s: constructor built a reader (%T); the join would start before the topic wait", tc.c.Name, tc.c.Reader)
		}
		if tc.c.reader.topic != tc.topic || tc.c.reader.groupID != "group-from-env" {
			t.Fatalf("%s: lazy reader topic=%q group=%q", tc.c.Name, tc.c.reader.topic, tc.c.reader.groupID)
		}
		if len(tc.c.wait.topics) != 1 || tc.c.wait.topics[0] != tc.topic {
			t.Fatalf("%s: wait topics = %v, want the consumed topic", tc.c.Name, tc.c.wait.topics)
		}
		_ = tc.c.Close() // before Run: nothing to release but the DLQ writer
	}
}

// fakeReader records only whether it was closed.
type fakeReader struct{ closed bool }

func (*fakeReader) FetchMessage(context.Context) (kafkago.Message, error) {
	return kafkago.Message{}, io.EOF
}

func (*fakeReader) CommitMessages(context.Context, ...kafkago.Message) error { return nil }

func (r *fakeReader) Close() error { r.closed = true; return nil }
