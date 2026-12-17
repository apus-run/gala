package mail_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/apus-run/gala/components/mail"
)

func TestSenderFunc(t *testing.T) {
	var got mail.Message
	sender := mail.SenderFunc(func(ctx context.Context, msg mail.Message) (mail.Receipt, error) {
		got = msg
		return mail.Receipt{Provider: "test", MessageID: "id-1"}, nil
	})

	receipt, err := sender.Send(context.Background(), mail.Message{Subject: "hi"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if receipt.Provider != "test" || receipt.MessageID != "id-1" {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	if got.Subject != "hi" {
		t.Fatalf("message not passed through: %+v", got)
	}
}

// senderRecorder 是核心 Sender 的进程内假实现，记录收到的每条消息。
// 零值可用。
// senderRecorder is the in-process fake core Sender, recording every received
// message. The zero value is ready to use.
type senderRecorder struct {
	mu       sync.Mutex
	messages []mail.Message

	// Receipt 与 Err 必须在首次 Send 前配置，之后不得并发修改。
	// Receipt and Err must be configured before the first Send and must not be modified concurrently afterwards.
	Receipt mail.Receipt
	Err     error
}

var _ mail.Sender = (*senderRecorder)(nil)

// Send 记录消息的深拷贝，然后返回预配置的 Receipt 或 Err。
// Send records a deep copy of the message, then returns the configured Receipt or Err.
func (r *senderRecorder) Send(ctx context.Context, msg mail.Message) (mail.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return mail.Receipt{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, cloneMessage(msg))
	if r.Err != nil {
		return mail.Receipt{}, r.Err
	}
	return r.Receipt, nil
}

// Messages 对每条消息再次深拷贝，可安全并发调用。
// Messages deep-copies every message again; it is safe for concurrent use.
func (r *senderRecorder) Messages() []mail.Message {
	r.mu.Lock()
	defer r.mu.Unlock()

	messages := make([]mail.Message, len(r.messages))
	for i := range r.messages {
		messages[i] = cloneMessage(r.messages[i])
	}
	return messages
}

// cloneMessage 深拷贝 ReplyTo、所有地址 Slice、Headers、Tags、
// Attachments Slice 以及每个 Attachment.Content。
// cloneMessage deep-copies ReplyTo, every address slice, Headers, Tags, the
// Attachments slice and each Attachment.Content.
func cloneMessage(msg mail.Message) mail.Message {
	out := msg
	if msg.ReplyTo != nil {
		replyTo := *msg.ReplyTo
		out.ReplyTo = &replyTo
	}
	out.To = slices.Clone(msg.To)
	out.Cc = slices.Clone(msg.Cc)
	out.Bcc = slices.Clone(msg.Bcc)
	out.Headers = maps.Clone(msg.Headers)
	out.Tags = maps.Clone(msg.Tags)
	if msg.Attachments != nil {
		out.Attachments = make([]mail.Attachment, len(msg.Attachments))
		for i, a := range msg.Attachments {
			a.Content = bytes.Clone(a.Content)
			out.Attachments[i] = a
		}
	}
	return out
}

func TestRecorderDeepCopiesMessages(t *testing.T) {
	recorder := &senderRecorder{Receipt: mail.Receipt{Provider: "fake", MessageID: "id-1"}}

	msg := validMessage()
	want := validMessage()

	receipt, err := recorder.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if receipt != recorder.Receipt {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}

	// 调用方在 Send 之后修改原消息，不得影响已记录内容。
	msg.To[0].Email = "changed@example.com"
	msg.Cc[0].Email = "changed-cc@example.com"
	msg.Bcc[0].Email = "changed-bcc@example.com"
	msg.Headers["X-Entity-Ref-ID"] = "changed"
	msg.Tags["kind"] = "changed"
	msg.Attachments[0].Filename = "changed.txt"
	msg.Attachments[0].Content[0] = 'X'
	msg.ReplyTo.Email = "changed@example.com"

	recorded := recorder.Messages()
	if len(recorded) != 1 {
		t.Fatalf("want 1 message, got %d", len(recorded))
	}
	if !reflect.DeepEqual(recorded[0], want) {
		t.Fatalf("recorded message affected by caller mutation:\ngot  %+v\nwant %+v", recorded[0], want)
	}

	// 读取结果同样是深拷贝：修改返回值不影响后续读取。
	recorded[0].Subject = "changed"
	recorded[0].To[0].Email = "returned@example.com"
	recorded[0].Cc[0].Email = "returned-cc@example.com"
	recorded[0].Bcc[0].Email = "returned-bcc@example.com"
	recorded[0].ReplyTo.Email = "returned-reply@example.com"
	recorded[0].Headers["X-Entity-Ref-ID"] = "returned"
	recorded[0].Tags["kind"] = "returned"
	recorded[0].Attachments[0].Filename = "returned.txt"
	recorded[0].Attachments[0].Content[0] = 'Y'
	again := recorder.Messages()
	if !reflect.DeepEqual(again[0], want) {
		t.Fatal("Messages() result is not isolated from callers")
	}
}

func TestRecorderReturnsConfiguredError(t *testing.T) {
	sentinel := errors.New("configured failure")
	recorder := &senderRecorder{Err: sentinel}

	_, err := recorder.Send(context.Background(), validMessage())
	if !errors.Is(err, sentinel) {
		t.Fatalf("want configured error, got %v", err)
	}
	if len(recorder.Messages()) != 1 {
		t.Fatal("message must still be recorded on configured error")
	}
}

func TestRecorderHonoursContext(t *testing.T) {
	recorder := &senderRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := recorder.Send(ctx, validMessage())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if len(recorder.Messages()) != 0 {
		t.Fatal("cancelled send must not be recorded")
	}
}

func sendWelcome(ctx context.Context, sender mail.Sender, to mail.Address) error {
	_, err := sender.Send(ctx, mail.Message{
		From:    mail.Address{Email: "hello@example.com"},
		To:      []mail.Address{to},
		Subject: "欢迎使用 Gala",
		Text:    "欢迎加入。",
	})
	return err
}

func ExampleSender_recorder() {
	ctx := context.Background()
	to := mail.Address{Email: "alice@example.com"}
	var recorder senderRecorder
	if err := sendWelcome(ctx, &recorder, to); err != nil {
		fmt.Println("发送欢迎邮件失败", err)
		return
	}

	messages := recorder.Messages()
	fmt.Println("邮件数量", len(messages))
	for _, message := range messages {
		for _, recipient := range message.To {
			fmt.Println("收件人", recipient.Email)
		}
		fmt.Println("抄送人数", len(message.Cc))
		fmt.Println("密送人数", len(message.Bcc))
	}

	sendErr := errors.New("邮件服务暂不可用")
	failing := &senderRecorder{Err: sendErr}
	err := sendWelcome(ctx, failing, to)
	fmt.Println("返回预期错误", errors.Is(err, sendErr))
	fmt.Println("失败时记录的发送尝试", len(failing.Messages()))

	// Output:
	// 邮件数量 1
	// 收件人 alice@example.com
	// 抄送人数 0
	// 密送人数 0
	// 返回预期错误 true
	// 失败时记录的发送尝试 1
}

func validMessage() mail.Message {
	return mail.Message{
		From:    mail.Address{Name: "Gala", Email: "hello@example.com"},
		To:      []mail.Address{{Name: "收件人", Email: "to@example.com"}},
		Cc:      []mail.Address{{Email: "cc@example.com"}},
		Bcc:     []mail.Address{{Email: "bcc@example.com"}},
		ReplyTo: &mail.Address{Email: "reply@example.com"},
		Subject: "契约测试",
		Text:    "text body",
		HTML:    `<strong>html body</strong> <img src="cid:logo">`,
		Headers: map[string]string{"X-Entity-Ref-ID": "abc"},
		Tags:    map[string]string{"kind": "contract"},
		Attachments: []mail.Attachment{
			{Filename: "a.txt", ContentType: "text/plain", Content: []byte("hello")},
			{Filename: "logo.png", ContentType: "image/png", ContentID: "logo", Content: []byte{0x89, 'P', 'N', 'G'}},
		},
	}
}
