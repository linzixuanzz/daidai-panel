package service

import (
	"net/smtp"
	"strings"
	"testing"
)

// 「发件人」可以填显示名称：信封发件人（MAIL FROM）必须始终是邮箱地址，名字只进邮件头 From（#207）。
func TestSendEmailSeparatesEnvelopeFromAndHeaderFrom(t *testing.T) {
	oldPlain := smtpSendMail
	defer func() { smtpSendMail = oldPlain }()

	cases := []struct {
		name         string
		user         string
		from         string
		wantEnvelope string
		wantHeader   string
	}{
		{"只有中文名字", "sender@example.com", "呆呆面板", "sender@example.com", "=?utf-8?q?=E5=91=86=E5=91=86=E9=9D=A2=E6=9D=BF?= <sender@example.com>"},
		{"带空格的英文名字", "sender@example.com", "Daidai Panel", "sender@example.com", `"Daidai Panel" <sender@example.com>`},
		{"名字加地址", "sender@example.com", "呆呆面板 <other@example.com>", "other@example.com", "=?utf-8?q?=E5=91=86=E5=91=86=E9=9D=A2=E6=9D=BF?= <other@example.com>"},
		{"裸地址", "sender@example.com", "other@example.com", "other@example.com", "other@example.com"},
		{"留空", "sender@example.com", "", "sender@example.com", "sender@example.com"},
		// 有的服务商登录账号不是邮箱：留空时 from 回落成账号，不能被当成「只填了名字」。
		{"留空且账号不是邮箱", "apikey", "", "apikey", "apikey"},
		// 没有账号可回落，保持旧行为。
		{"只有名字但没有账号", "", "呆呆面板", "呆呆面板", "呆呆面板"},
		// 账号是内网中继的登录名、不是邮箱：拼不出合法地址，本地发件人保持旧行为。
		{"只有名字且账号不是邮箱", "relay-user", "noreply", "noreply", "noreply"},
		// 解析不了又含 @，保持旧行为。
		{"认不出来的写法", "sender@example.com", "呆呆 other@example.com", "呆呆 other@example.com", "呆呆 other@example.com"},
	}

	for _, tc := range cases {
		for _, format := range []string{"", NotifyContentHTML} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				var envelope, message string
				smtpSendMail = func(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
					envelope, message = from, string(msg)
					return nil
				}
				cfg := map[string]string{
					"smtp_host": "smtp.example.com",
					"smtp_port": "587",
					"smtp_user": tc.user,
					"smtp_pass": "secret",
					"from":      tc.from,
					"to":        "one@example.com",
				}
				if err := sendEmailWithFormat(cfg, "日报", "正文", format); err != nil {
					t.Fatalf("send email: %v", err)
				}
				if envelope != tc.wantEnvelope {
					t.Fatalf("envelope from = %q, want %q", envelope, tc.wantEnvelope)
				}
				if fromLine, _, _ := strings.Cut(message, "\r\n"); fromLine != "From: "+tc.wantHeader {
					t.Fatalf("from line = %q, want %q", fromLine, "From: "+tc.wantHeader)
				}
			})
		}
	}
}

// 裸地址与留空是老用户的现有配置，整份报文必须与分开计算之前逐字节一致，所以期望值写死。
func TestSendEmailBareAddressKeepsLegacyMessage(t *testing.T) {
	oldPlain := smtpSendMail
	defer func() { smtpSendMail = oldPlain }()

	const plainTail = "\r\nTo: one@example.com\r\nSubject: 日报\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n正文"
	const htmlTail = "\r\nTo: one@example.com\r\nSubject: 日报\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n=E6=AD=A3=E6=96=87"

	cases := []struct {
		from   string
		format string
		want   string
	}{
		{"other@example.com", "", "From: other@example.com" + plainTail},
		{"other@example.com", NotifyContentHTML, "From: other@example.com" + htmlTail},
		{"", "", "From: sender@example.com" + plainTail},
		{"", NotifyContentHTML, "From: sender@example.com" + htmlTail},
	}
	for _, tc := range cases {
		var message string
		smtpSendMail = func(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
			message = string(msg)
			return nil
		}
		cfg := map[string]string{
			"smtp_host": "smtp.example.com",
			"smtp_port": "587",
			"smtp_user": "sender@example.com",
			"smtp_pass": "secret",
			"from":      tc.from,
			"to":        "one@example.com",
		}
		if err := sendEmailWithFormat(cfg, "日报", "正文", tc.format); err != nil {
			t.Fatalf("send email (from=%q format=%q): %v", tc.from, tc.format, err)
		}
		if message != tc.want {
			t.Fatalf("message changed (from=%q format=%q):\n got %q\nwant %q", tc.from, tc.format, message, tc.want)
		}
	}
}
