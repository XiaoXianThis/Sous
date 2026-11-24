package cloudsvc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Mailer sends the one-time login code.
type Mailer interface {
	SendCode(ctx context.Context, to, code string) error
}

// LogMailer writes codes to the server log. Development and tests only.
type LogMailer struct {
	mu   sync.Mutex
	Last map[string]string // email → last code, for tests
}

func (m *LogMailer) SendCode(_ context.Context, to, code string) error {
	m.mu.Lock()
	if m.Last == nil {
		m.Last = map[string]string{}
	}
	m.Last[to] = code
	m.mu.Unlock()
	slog.Warn("cloud: login code (log mailer, development only)", "email", to, "code", code)
	return nil
}

// Code returns the last code sent to email.
func (m *LogMailer) Code(email string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Last[email]
}

type smtpMailer struct{ cfg MailConfig }

func (m smtpMailer) SendCode(ctx context.Context, to, code string) error {
	if strings.ContainsAny(to, "\r\n") {
		return errors.New("invalid recipient")
	}
	addr := net.JoinHostPort(m.cfg.Host, strconv.Itoa(m.cfg.Port))
	body := strings.Join([]string{
		"From: " + m.cfg.From,
		"To: " + to,
		"Subject: =?UTF-8?B?" + b64("Sous 登录验证码") + "?=",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"Content-Transfer-Encoding: 8bit",
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"",
		"你的 Sous 登录验证码是：" + code,
		"",
		"验证码 10 分钟内有效，只能使用一次。如果不是你本人操作，请忽略这封邮件。",
		"",
	}, "\r\n")
	d := net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if m.cfg.Port == 465 {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if m.cfg.Port != 465 {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("smtp server does not offer STARTTLS")
		}
		if err := c.StartTLS(&tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if m.cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", m.cfg.Username, os.Getenv(m.cfg.PasswordEnv), m.cfg.Host)); err != nil {
			return err
		}
	}
	if err := c.Mail(addressOf(m.cfg.From)); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprint(w, body); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func addressOf(from string) string {
	if i, j := strings.LastIndex(from, "<"), strings.LastIndex(from, ">"); i >= 0 && j > i {
		return from[i+1 : j]
	}
	return from
}
