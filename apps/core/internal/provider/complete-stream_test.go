package provider

import (
	"errors"
	"io"
	"testing"
)

func TestCompleteStreamRejectsCleanEarlyEOF(t *testing.T) {
	for _, tc := range []struct{ kind, delta, terminal string }{
		{"openai-chat", `{"choices":[{"delta":{"content":"partial"}}]}`, `[DONE]`},
		{"openai-responses", `{"type":"response.output_text.delta","delta":"partial"}`, `{"type":"response.completed"}`},
		{"anthropic-messages", `{"type":"message_start","message":{"usage":{"input_tokens":3}}}`, `{"type":"message_stop"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			for _, completed := range []bool{false, true} {
				stream := "data: " + tc.delta + "\n\n"
				if completed {
					stream += "data: " + tc.terminal + "\n\n"
				}
				f := newFake(t, 200, stream)
				p, err := New(Config{Kind: tc.kind, BaseURL: f.URL, Client: f.Client()})
				if err != nil {
					t.Fatal(err)
				}
				out, err := p.Stream(t.Context(), (Request{Model: "fixture"}).WithCompleteStream(), nil)
				if !completed && (!errors.Is(err, io.ErrUnexpectedEOF) || out.Message.PlainText() != "") || completed && err != nil {
					t.Fatalf("completed=%v output=%+v error=%v", completed, out, err)
				}
				if tc.kind == "anthropic-messages" && out.Usage.InputTokens != 3 {
					t.Fatalf("interrupted stream lost reported usage: %+v", out.Usage)
				}
			}
		})
	}
}

func TestCompleteStreamClassifiesStructuredFailures(t *testing.T) {
	for _, tc := range []struct{ kind, payload, want string }{
		{"openai-chat", `{"error":{"code":"insufficient_quota","message":"details"}}`, CauseQuota},
		{"openai-responses", `{"type":"response.failed","response":{"error":{"code":"invalid_prompt","message":"details"}}}`, CauseBadRequest},
		{"openai-responses", `{"type":"error","code":"rate_limit_exceeded","message":"details"}`, CauseRateLimited},
		{"anthropic-messages", `{"type":"error","error":{"type":"authentication_error","message":"details"}}`, CauseAuth},
	} {
		t.Run(tc.kind+"/"+tc.want, func(t *testing.T) {
			f := newFake(t, 200, "data: "+tc.payload+"\n\n")
			p, err := New(Config{Kind: tc.kind, BaseURL: f.URL, Client: f.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Stream(t.Context(), (Request{Model: "fixture"}).WithCompleteStream(), nil)
			if cause, status := FailureCause(err); err == nil || cause != tc.want || status != 0 {
				t.Fatalf("cause/status = %q/%d (%v)", cause, status, err)
			}
		})
	}
}
