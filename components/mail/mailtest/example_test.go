package mailtest_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/apus-run/gala/components/mail"
	"github.com/apus-run/gala/components/mail/mailtest"
)

func sendWelcome(ctx context.Context, sender mail.Sender, to mail.Address) error {
	_, err := sender.Send(ctx, mail.Message{
		From:    mail.Address{Email: "hello@example.com"},
		To:      []mail.Address{to},
		Subject: "欢迎使用 Gala",
		Text:    "欢迎加入。",
	})
	return err
}

func ExampleRecorder() {
	ctx := context.Background()
	to := mail.Address{Email: "alice@example.com"}
	var recorder mailtest.Recorder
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
	failing := &mailtest.Recorder{Err: sendErr}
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
