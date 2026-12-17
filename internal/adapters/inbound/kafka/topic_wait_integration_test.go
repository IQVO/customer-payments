//go:build integration

package kafka_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/testcontainers/testcontainers-go"
	tckafka "github.com/testcontainers/testcontainers-go/modules/kafka"

	kafkaconsumer "github.com/IQVO/customer-payments/internal/adapters/inbound/kafka"
	"github.com/IQVO/customer-payments/internal/application/usecases"
)

// ADR 0010: a consumer group that joins while its topic does not exist yet
// must pick the topic up once it appears, without a restart. The three
// consumers of the service (checkout, order-sourcing, shipping-and-tracking)
// start BEFORE their topics exist; the topics and one valid event each appear
// afterwards; the inbox must hold all three claims.
//
// The broker here has topic auto-creation DISABLED (the shared kafkatest
// broker auto-creates, which would mask the defect) and the group coordinator
// is bootstrapped BEFORE the consumers start. Both matter:
//
//   - On a broker that auto-creates topics the consumer's own metadata round
//     trips create the topic, so the missing-topic window never exists.
//   - On a fresh cluster the FIRST group join fails for several seconds with
//     Group Coordinator Not Available (the internal offsets topic is still
//     bootstrapping); a topic appearing inside that window beats the first
//     successful join and masks the defect. A throwaway group bootstraps the
//     coordinator first, so each consumer's join succeeds immediately while
//     its topic is still missing: kafka-go's leader then assigns no partitions
//     and, with WatchPartitionChanges off (the default, and this repo's
//     reader), nothing ever triggers the rebalance when the topic appears.

var (
	noAutoCreateOnce    sync.Once
	noAutoCreateBrokers []string
	noAutoCreateErr     error
)

// startKafkaNoAutoCreate starts this file's dedicated Kafka container with
// auto.create.topics.enable=false.
func startKafkaNoAutoCreate(t *testing.T) []string {
	t.Helper()
	noAutoCreateOnce.Do(func() {
		ctx := context.Background()
		container, err := tckafka.Run(ctx, "confluentinc/confluent-local:7.6.1",
			tckafka.WithClusterID("customer-payments-topic-wait-itest"),
			testcontainers.WithEnv(map[string]string{"KAFKA_AUTO_CREATE_TOPICS_ENABLE": "false"}),
		)
		if err != nil {
			noAutoCreateErr = err
			return
		}
		t.Cleanup(func() { _ = container.Terminate(context.Background()) })
		noAutoCreateBrokers, noAutoCreateErr = container.Brokers(ctx)
	})
	if noAutoCreateErr != nil {
		t.Fatalf("start no-auto-create kafka container: %v", noAutoCreateErr)
	}
	return noAutoCreateBrokers
}

// TestEveryConsumerPicksUpItsTopicCreatedAfterStart is the red-first evidence
// for the topic-existence wait (ADR 0010): on a fresh cluster the sibling
// contexts' topics do not exist until their first event, and the reader
// joined against the missing topic and stayed silent.
func TestEveryConsumerPicksUpItsTopicCreatedAfterStart(t *testing.T) {
	brokers := startKafkaNoAutoCreate(t)
	bootstrapGroupCoordinator(t, brokers)
	r := newRig(t)
	c := usecases.Consumer{Deps: r.deps}
	authID := r.authorize()
	stamp := time.Now().UnixNano()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// No topic is created here on purpose: none may exist when the consumers start.
	late := []struct {
		consumer *kafkaconsumer.Consumer
		topic    string
		event    []byte
	}{
		{kafkaconsumer.NewCheckoutConsumer(brokers, fmt.Sprintf("late-checkout-%d", stamp), c, logger),
			kafkaconsumer.CheckoutTopic, completed(t, "late-checkout", authID)},
		{kafkaconsumer.NewOrderSourcingConsumer(brokers, fmt.Sprintf("late-sourcing-%d", stamp), c, logger),
			kafkaconsumer.OrderSourcingTopic, shipped(t, "late-sourcing", 1, "TRK1")},
		{kafkaconsumer.NewShippingConsumer(brokers, fmt.Sprintf("late-shipping-%d", stamp), c, logger),
			kafkaconsumer.ShippingAndTrackingTopic, message(t, "late-shipping", kafkaconsumer.TypePackageReturned,
				map[string]any{"trackingNumber": "TRK9", "orderId": "ord-9"})},
	}
	for _, l := range late {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = l.consumer.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done; _ = l.consumer.Close() })
	}

	// Leave the consumers alone against the missing topics: the group joins
	// succeed (the coordinator is up) and assign nothing.
	time.Sleep(3 * time.Second)

	for _, l := range late {
		createTopic(t, brokers, l.topic)
		publish(t, brokers, l.topic, l.event)
	}
	deadline := time.Now().Add(90 * time.Second)
	for r.store.Counts().Inbox != len(late) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the consumers to pick their topics up after they appeared: inbox = %d, want %d",
				r.store.Counts().Inbox, len(late))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// createTopic creates a one-partition topic and waits for its leader.
func createTopic(t *testing.T, brokers []string, topic string) {
	t.Helper()
	conn, err := kafkago.Dial("tcp", brokers[0])
	if err != nil {
		t.Fatalf("dial broker: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.CreateTopics(kafkago.TopicConfig{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}); err != nil {
		t.Fatalf("create topic %s: %v", topic, err)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if parts, err := conn.ReadPartitions(topic); err == nil && len(parts) == 1 && parts[0].Leader.ID != 0 {
			return
		}
	}
	t.Fatalf("topic %s never got a leader", topic)
}

// publish writes the messages to topic, retrying while the leader settles.
func publish(t *testing.T, brokers []string, topic string, values ...[]byte) {
	t.Helper()
	w := &kafkago.Writer{Addr: kafkago.TCP(brokers...), Topic: topic, RequiredAcks: kafkago.RequireAll, BatchTimeout: 10 * time.Millisecond}
	defer func() { _ = w.Close() }()
	msgs := make([]kafkago.Message, len(values))
	for i, v := range values {
		msgs[i] = kafkago.Message{Key: []byte("k"), Value: v}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	for ctx.Err() == nil {
		if err = w.WriteMessages(ctx, msgs...); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("publish to %s: %v", topic, err)
}

// bootstrapGroupCoordinator joins a throwaway group on a throwaway topic and
// commits one offset, so the cluster's group coordinator (the internal
// offsets topic) is fully up before the consumers under test start.
func bootstrapGroupCoordinator(t *testing.T, brokers []string) {
	t.Helper()
	topic := fmt.Sprintf("bootstrap.itest-%d", time.Now().UnixNano())
	createTopic(t, brokers, topic)
	publish(t, brokers, topic, []byte("bootstrap"))
	rd := kafkago.NewReader(kafkago.ReaderConfig{Brokers: brokers, Topic: topic, GroupID: "bootstrap-" + topic, StartOffset: kafkago.FirstOffset})
	defer func() { _ = rd.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	m, err := rd.FetchMessage(ctx)
	if err != nil {
		t.Fatalf("bootstrap reader: %v", err)
	}
	if err := rd.CommitMessages(ctx, m); err != nil {
		t.Fatalf("bootstrap commit: %v", err)
	}
}
