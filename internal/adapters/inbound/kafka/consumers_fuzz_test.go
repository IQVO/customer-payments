package kafka_test

import (
	"encoding/json"
	"errors"
	"testing"

	kafkaconsumer "github.com/IQVO/customer-payments/internal/adapters/inbound/kafka"
	"github.com/IQVO/customer-payments/internal/application/ports"
)

var fuzzedTypes = []string{
	kafkaconsumer.TypeCheckoutCompleted, kafkaconsumer.TypeFulfillmentShipped, kafkaconsumer.TypeFulfillmentCancelled,
	kafkaconsumer.TypeFulfillmentUnsourcing, kafkaconsumer.TypePackageLost, kafkaconsumer.TypePackageReturned,
	"com.retailnetwork.somebody.else.Unrelated",
}

// FuzzConsumersEventData drives the real use cases (in-memory store, one live authorization) with a
// well-formed CloudEvent around ANY data payload: it never panics, and the outcome is either handled
// (nil) or classified as poison (dead-lettered). The only retryable outcome allowed is ports.ErrNotFound:
// CheckoutCompleted naming an authorization this service does not hold is retried with capped backoff
// and dead-lettered after domainMaxHandlerAttempts (bounded, see PBT.md "Observations"). Any other
// error would make the run loop retry a message that can never succeed.
func FuzzConsumersEventData(f *testing.F) {
	f.Add(uint8(0), []byte(`{"sessionId":"cs-1","orderId":"ord-1","authorizationId":"pay-1"}`))
	f.Add(uint8(1), []byte(`{"orderId":"ord-1","groupNo":1,"trackingNumbers":["T1"]}`))
	f.Add(uint8(2), []byte(`{"orderId":"","groupNo":-5}`))
	f.Add(uint8(4), []byte(`{"orderId":"ord-1","trackingNumber":"T1"}`))
	f.Add(uint8(5), []byte(`null`))
	f.Fuzz(func(t *testing.T, typeIdx uint8, data []byte) {
		r := newRig(t)
		r.authorize()
		typ := fuzzedTypes[int(typeIdx)%len(fuzzedTypes)]
		env := map[string]any{
			"specversion": "1.0", "id": "ev-1", "source": "/fuzz", "type": typ, "subject": "subject-1",
			"time": "2026-10-25T10:00:00Z", "datacontenttype": "application/json",
		}
		if json.Valid(data) {
			env["data"] = json.RawMessage(data)
		} else {
			env["data"] = string(data)
		}
		raw, err := json.Marshal(env)
		if err != nil {
			t.Skip()
		}
		for _, c := range []*kafkaconsumer.Consumer{r.checkout, r.sourcing, r.shipping} {
			if err := c.HandleMessage(t.Context(), raw); err != nil && !errors.Is(err, kafkaconsumer.ErrPoison) && !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("%s returned a retryable error %v for %s data %q", c.Name, err, typ, data)
			}
		}
	})
}

// FuzzConsumersRawMessage: any bytes on the topic never panic a consumer and are skipped (nil).
func FuzzConsumersRawMessage(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`not json`))
	f.Add([]byte{0x00, 0xff, '{'})
	f.Fuzz(func(t *testing.T, raw []byte) {
		r := newRig(t)
		for _, c := range []*kafkaconsumer.Consumer{r.checkout, r.sourcing, r.shipping} {
			if err := c.HandleMessage(t.Context(), raw); err != nil {
				t.Fatalf("%s returned %v for raw %q", c.Name, err, raw)
			}
		}
	})
}
