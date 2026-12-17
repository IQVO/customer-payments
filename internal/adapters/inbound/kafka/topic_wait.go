package kafka

import (
	"context"
	"log/slog"
	"sync"
	"time"

	kafkago "github.com/segmentio/kafka-go"
)

// topicWait delays a consumer group join until every topic the consumer
// reads exists on the cluster (ADR 0010). The gap this closes was verified
// against a real broker: kafka-go's group leader assigns NO partitions for a topic that is
// missing at join time ("received empty assignments"), and with
// WatchPartitionChanges off (the default, and this repo's readers) nothing
// ever triggers the rebalance when the topic later comes into being — the
// consumer stays silent until a restart, forever on a fresh cluster before
// the first write. Reproduced by the red-first test: a reader constructed
// against a missing topic, the topic created 3 s later, and the reader
// still fetched nothing.
//
// The wait polls the broker metadata for the consumed topics and only then
// lets the reader be constructed (see lazyReader: the group join starts in
// kafkago.NewReader itself, not at the first fetch). It has NO upper bound
// (a fresh cluster may take arbitrarily long to publish its first event),
// logs the wait at most every ~10 s, and exits cleanly on a cancelled
// context (a clean stop is a success). It never creates a topic and
// never touches /readyz: readiness keeps checking the broker, not the
// topics.
type topicWait struct {
	brokers []string
	topics  []string
	logger  *slog.Logger

	// probe, sleep and logEvery are test hooks; nil/zero => the real
	// metadata round trip, the real ctx-cancellable sleep, ~10 s.
	probe    func(ctx context.Context, brokers, topics []string) (map[string]bool, error)
	sleep    sleepFunc
	logEvery time.Duration
}

const (
	// topicWaitInitial doubles on every miss, capped at topicWaitMax.
	topicWaitInitial = 250 * time.Millisecond
	topicWaitMax     = 5 * time.Second
	// topicWaitLogEvery bounds how often the still-waiting line is logged.
	topicWaitLogEvery = 10 * time.Second
	// topicWaitRequestTimeout bounds one metadata round trip.
	topicWaitRequestTimeout = 5 * time.Second
)

// newTopicWait builds the wait for one consumer's topic.
func newTopicWait(brokers []string, topic string, logger *slog.Logger) topicWait {
	return topicWait{brokers: brokers, topics: []string{topic}, logger: defaultLogger(logger)}
}

// await blocks until every topic in w.topics exists with a leader, and
// returns nil. It gives up only on a cancelled context (returning its error
// so a clean stop stays clean); there is no timeout, by decision.
func (w topicWait) await(ctx context.Context) error {
	if len(w.brokers) == 0 || len(w.topics) == 0 {
		return nil // a struct-literal consumer (unit tests) waits on nothing
	}
	probe, sleep, logEvery := w.hooks()
	logger := defaultLogger(w.logger)
	delay := topicWaitInitial
	var lastLog time.Time // zero: the first miss logs immediately
	for {
		exists, err := probe(ctx, w.brokers, w.topics)
		missing := missingTopics(w.topics, exists)
		if err == nil && len(missing) == 0 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(lastLog) >= logEvery {
			logger.InfoContext(ctx, "consumed topics do not exist yet; the consumer group has not joined",
				"missing_topics", missing, "error", sanitizeErr(err))
			lastLog = time.Now()
		}
		if err := sleep(ctx, delay); err != nil {
			return err
		}
		delay = min(2*delay, topicWaitMax)
	}
}

// hooks resolves the test hooks to their defaults.
func (w topicWait) hooks() (func(context.Context, []string, []string) (map[string]bool, error), sleepFunc, time.Duration) {
	probe, sleep, logEvery := w.probe, w.sleep, w.logEvery
	if probe == nil {
		probe = metadataProbe
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	if logEvery <= 0 {
		logEvery = topicWaitLogEvery
	}
	return probe, sleep, logEvery
}

// missingTopics returns the wanted topics absent from exists.
func missingTopics(topics []string, exists map[string]bool) []string {
	var missing []string
	for _, t := range topics {
		if !exists[t] {
			missing = append(missing, t)
		}
	}
	return missing
}

// metadataProbe asks the cluster for the named topics' metadata over a
// FRESH transport. Freshness is not optional: kafka-go's transport serves
// metadata requests from its cached cluster layout, so a shared transport
// would keep answering "does not exist" after the topic appeared
// (outbound/kafka's BrokerCheck dials fresh for the same reason). The cache
// is populated only by the transport's own discovery request, which asks
// for ALL topics, so this probe observes the cluster without ever creating
// a topic: the service never creates the topics it consumes (ADR 0010).
func metadataProbe(ctx context.Context, brokers, topics []string) (map[string]bool, error) {
	transport := &kafkago.Transport{}
	defer transport.CloseIdleConnections()
	client := &kafkago.Client{Addr: kafkago.TCP(brokers...), Transport: transport, Timeout: topicWaitRequestTimeout}
	resp, err := client.Metadata(ctx, &kafkago.MetadataRequest{Addr: kafkago.TCP(brokers...), Topics: topics})
	if err != nil {
		return nil, err
	}
	exists := make(map[string]bool, len(topics))
	for _, t := range resp.Topics {
		if t.Error != nil {
			continue // unknown or decommissioning: not there yet
		}
		for _, p := range t.Partitions {
			if p.Leader.ID != 0 {
				exists[t.Name] = true
				break
			}
		}
	}
	return exists, nil
}

// lazyReader defers kafkago.NewReader until the topic wait has passed: the
// consumer group join starts INSIDE NewReader (verified against a real
// broker), so a reader constructed before its topic exists joins against
// nothing and never recovers. open builds the real reader exactly once,
// after await returned nil; a Reader injected on the consumer struct (unit
// tests' fakes) always wins.
type lazyReader struct {
	mu      sync.Mutex
	brokers []string
	topic   string
	groupID string
	built   Reader
}

// open returns injected when non-nil; otherwise it builds the real reader
// once and returns it. Call only after topicWait.await succeeded.
func (l *lazyReader) open(injected Reader) Reader {
	l.mu.Lock()
	defer l.mu.Unlock()
	if injected != nil {
		return injected
	}
	if l.built == nil {
		l.built = kafkago.NewReader(readerConfig(l.brokers, l.topic, l.groupID))
	}
	return l.built
}

// close releases the injected reader, or the one open built; nil (never
// opened, nothing injected) is a no-op, so Close before Run stays safe.
func (l *lazyReader) close(injected Reader) error {
	l.mu.Lock()
	r := injected
	if r == nil {
		r = l.built
	}
	l.mu.Unlock()
	if r == nil {
		return nil
	}
	return r.Close()
}
