package rmq

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/apache/rocketmq-client-go/v2/primitive"
	"github.com/apus-run/gala/components/mq"
)

func TestOperationPassesThroughRocketMQ(t *testing.T) {
	now := time.Now().UTC()
	op := mq.Operation{ID: "支付/1", EventID: "分项-一", CreatedAt: now}
	charge, err := op.StepKey("billing", "charge", mq.PerOperation)
	if err != nil {
		t.Fatal(err)
	}
	op.Deadlines = map[string]time.Time{charge: now.Add(time.Hour)}
	m := mq.NewOrderlyMessage("events", "order-42", nil)
	if err := op.WriteTo(m); err != nil {
		t.Fatal(err)
	}
	sdk := &recordingProducer{result: &primitive.SendResult{Status: primitive.SendOK}}
	p := &Producer{producer: sdk}
	if _, err := p.Send(t.Context(), m); err != nil || len(sdk.messages) != 1 {
		t.Fatalf("sent %d messages, err %v", len(sdk.messages), err)
	}
	wire := sdk.messages[0]
	properties := []byte(wire.MarshallProperties())
	calls := 0
	h := mq.OperationHandler{Handle: func(_ context.Context, msg *mq.MessageExt, got mq.Operation) error {
		if !reflect.DeepEqual(got, op) || msg.PartitionKey != "order-42" {
			t.Fatalf("identity %v", got)
		}
		calls++
		return nil
	}}
	for _, id := range []string{"first", "replay"} {
		delivery := &primitive.MessageExt{
			Message: primitive.Message{Topic: wire.Topic, Body: wire.Body},
			MsgId:   id,
		}
		delivery.UnmarshalProperties(properties)
		if err := handleMessages(t.Context(), h, []*primitive.MessageExt{delivery}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestRocketMQRejectsInvalidForwardedOperationIDs(t *testing.T) {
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
			sdk := &recordingProducer{result: &primitive.SendResult{Status: primitive.SendOK}}
			p := &Producer{producer: sdk}
			msg := mq.NewMessage("events", nil).WithProperties(tc.properties)
			if _, err := p.Send(t.Context(), msg); err == nil || len(sdk.messages) != 0 {
				t.Fatalf("sent %d messages, err %v", len(sdk.messages), err)
			}
		})
	}
}

func TestRocketMQValidatesEffectiveOperationProperties(t *testing.T) {
	for _, invalid := range []struct{ name, text string }{
		{"invalid-utf8", "a\xffb"}, {"U+0001", "a\x01b"}, {"U+0002", "a\x02b"},
	} {
		props := map[string]string{mq.OperationIDProperty: "op"}
		for _, tc := range []struct {
			name string
			msg  *mq.Message
		}{
			{"tag", mq.NewMessage("events", nil).WithProperties(props).WithTag(invalid.text)},
			{"partition-key", mq.NewOrderlyMessage("events", invalid.text, nil).WithProperties(props)},
			{"property-name", mq.NewMessage("events", nil).WithProperties(map[string]string{mq.OperationIDProperty: "op", invalid.text: "note"})},
			{"property-value", mq.NewMessage("events", nil).WithProperties(map[string]string{mq.OperationIDProperty: "op", "note": invalid.text})},
		} {
			t.Run(tc.name+"/"+invalid.name, func(t *testing.T) {
				sdk := &recordingProducer{result: &primitive.SendResult{Status: primitive.SendOK}}
				p := &Producer{producer: sdk}
				if _, err := p.Send(t.Context(), tc.msg); err == nil || len(sdk.messages) != 0 {
					t.Fatalf("sent %d messages, err %v", len(sdk.messages), err)
				}
			})
		}
	}
	t.Run("valid overrides", func(t *testing.T) {
		sdk := &recordingProducer{result: &primitive.SendResult{Status: primitive.SendOK}}
		p := &Producer{producer: sdk}
		msg := mq.NewOrderlyMessage("events", "order-42", nil).WithTag("paid").WithProperties(map[string]string{
			mq.OperationIDProperty: "op", primitive.PropertyTags: "a\x02b", primitive.PropertyShardingKey: "bad\xff",
		})
		if _, err := p.Send(t.Context(), msg); err != nil || len(sdk.messages) != 1 {
			t.Fatalf("sent %d messages, err %v", len(sdk.messages), err)
		}
		if sent := sdk.messages[0]; sent.GetTags() != "paid" || sent.GetShardingKey() != "order-42" {
			t.Fatalf("effective properties %v", sent.GetProperties())
		}
	})
}
