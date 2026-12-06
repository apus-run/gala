package rds

import (
	"reflect"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
)

func TestOperationSurvivesStreamRepublish(t *testing.T) {
	client, topic := setup(t)
	p := producer(t, factory(t, client))
	now := time.Now().UTC()
	op := mq.Operation{ID: "支付-1", EventID: "分项/一", CreatedAt: now}
	charge, err := op.StepKey("billing", "charge", mq.PerOperation)
	if err != nil {
		t.Fatal(err)
	}
	op.Deadlines = map[string]time.Time{charge: now.Add(time.Hour)}
	msg := mq.NewMessage(topic, []byte("order-42"))
	if err := op.WriteTo(msg); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := p.Send(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := client.XRange(t.Context(), StreamKey(topic), "-", "+").Result()
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries %d, err %v", len(entries), err)
	}
	var previous string
	for _, entry := range entries {
		m, err := decode(topic, entry.Values)
		if err != nil {
			t.Fatal(err)
		}
		got, err := mq.ReadOperation(m)
		if err != nil || !reflect.DeepEqual(got, op) || m.MsgID == previous {
			t.Fatalf("replay %v %s %v", got, m.MsgID, err)
		}
		previous = m.MsgID
	}
}

func TestStreamRejectsInvalidForwardedOperationIDs(t *testing.T) {
	const eventID = "gala.mq.event_id"
	for _, tc := range []struct {
		name       string
		properties map[string]string
	}{
		{"operation/invalid-utf8", map[string]string{mq.OperationIDProperty: "bad\xff"}},
		{"operation/U+0001", map[string]string{mq.OperationIDProperty: "part\x01one"}},
		{"operation/U+0002", map[string]string{mq.OperationIDProperty: "part\x02one"}},
		{"event/invalid-utf8", map[string]string{mq.OperationIDProperty: "payment", eventID: "bad\xff"}},
		{"event/U+0001", map[string]string{mq.OperationIDProperty: "payment", eventID: "part\x01one"}},
		{"event/U+0002", map[string]string{mq.OperationIDProperty: "payment", eventID: "part\x02one"}},
		{"event/without-operation", map[string]string{eventID: "orphan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, topic := setup(t)
			p := producer(t, factory(t, client))
			msg := mq.NewMessage(topic, nil).WithProperties(tc.properties)
			if _, err := p.Send(t.Context(), msg); err == nil {
				t.Error("Send accepted invalid operation properties")
			}
			if n, err := client.XLen(t.Context(), StreamKey(topic)).Result(); err != nil || n != 0 {
				t.Fatalf("stream length %d, err %v", n, err)
			}
		})
	}
}
