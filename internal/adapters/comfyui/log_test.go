package comfyui

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

func TestLogsWorkflow(t *testing.T) {
	const promptID = "5d2c7f0e-9a41-4c8e-b3a2-1f0e6d9c4b17"
	tests := []struct {
		name   string
		script func(s map[string][]reply)
		want   []string // messages in order
		failed bool
	}{
		{"success", func(map[string][]reply) {}, []string{"workflow queued", "workflow finished"}, false},
		{"server error, then success", func(s map[string][]reply) {
			s["/prompt"] = []reply{{status: 503, body: "busy"}, {file: "prompt_queued.json"}}
		}, []string{"provider request failed", "workflow queued", "workflow finished"}, false},
		{"out of memory", func(s map[string][]reply) {
			s["/history"] = []reply{{file: "history_oom.json"}}
		}, []string{"workflow queued", "workflow not finished"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			script := happy()
			tc.script(script)
			_, srv := newComfy(t, script)
			var rec logtest.Recorder
			c := newClient(t, srv.URL, func(cfg *Config) { cfg.Logger = rec.Logger() })
			_, err := c.Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(0), Aspect: domain.AspectVertical})
			if (err != nil) != tc.failed {
				t.Fatalf("error %v, want failure = %v", err, tc.failed)
			}
			got := rec.Records("")
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i, r := range got {
				if r.Message != tc.want[i] || r.Str("provider") != c.Name() || strings.Contains(r.String(), "girl waits") {
					t.Errorf("record %d: %v, want %q", i, r, tc.want[i])
				}
				if strings.HasPrefix(r.Message, "workflow") && r.Str("prompt_id") != promptID {
					t.Errorf("record %d: prompt id %q", i, r.Str("prompt_id"))
				}
			}
			if last := got[len(got)-1]; !last.Has("duration") || last.Has("error") != tc.failed {
				t.Errorf("last record %v", last)
			}
		})
	}
}

// A cleanup that fails is reported nowhere else.
func TestLogsFailedAbandon(t *testing.T) {
	_, srv := newComfy(t, happy())
	var rec logtest.Recorder
	c := newClient(t, srv.URL, func(cfg *Config) { cfg.Logger = rec.Logger() })
	srv.Close()
	c.abandon(context.Background(), "id-1")
	got := rec.Records("abandoned workflow stays queued")
	if len(got) != 1 || got[0].Level != slog.LevelWarn || got[0].Str("prompt_id") != "id-1" || !got[0].Has("error") {
		t.Errorf("got %v", rec.Records(""))
	}
}

// ComfyUI errors may quote the prompt, which is written from the chapter.
// The error keeps it, the log gets the status, the nodes and the exception.
func TestLogsDoNotQuoteComfyUI(t *testing.T) {
	const marker = "MARKER-from-comfyui"
	const promptID = "5d2c7f0e-9a41-4c8e-b3a2-1f0e6d9c4b17"
	tests := []struct {
		name, route string
		reply       reply
		wantLog     string
	}{
		{"server error", "/prompt", reply{status: 500, body: marker}, "queue prompt: HTTP 500"},
		{"rejected workflow", "/prompt", reply{status: 400, body: `{"error":{"message":"invalid"},"node_errors":{"6":{"class_type":"CLIPTextEncode","errors":[{"message":"bad","details":"` + marker + `"}]}}}`},
			"node 6 (CLIPTextEncode)"},
		{"rejected, not JSON", "/prompt", reply{status: 400, body: marker}, "HTTP 400"},
		{"unexpected queue answer", "/prompt", reply{body: marker}, "queue prompt: unexpected response"},
		{"unexpected history", "/history", reply{body: marker}, "poll history: unexpected response"},
		{"failed node", "/history", reply{body: `{"` + promptID + `":{"status":{"status_str":"error","messages":[["execution_error",{"node_id":"3","node_type":"KSampler","exception_type":"ValueError","exception_message":"` + marker + `"}]]}}}`},
			"node 3 (KSampler): ValueError"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			script := happy()
			script[tc.route] = []reply{tc.reply}
			_, srv := newComfy(t, script)
			var rec logtest.Recorder
			c := newClient(t, srv.URL, func(cfg *Config) { cfg.Logger = rec.Logger() })
			_, err := c.Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(0), Aspect: domain.AspectVertical})
			if err == nil || !strings.Contains(err.Error(), marker) {
				t.Fatalf("error %v does not quote the answer", err)
			}
			if got := ports.LogError(err).Error(); strings.Contains(got, marker) || !strings.Contains(got, tc.wantLog) {
				t.Errorf("the pipeline would log %q, want %q", got, tc.wantLog)
			}
			for _, r := range rec.Records("") {
				if strings.Contains(r.String(), marker) {
					t.Errorf("record quotes the answer: %v", r)
				}
			}
		})
	}
}

func TestUploadErrorIsNotQuoted(t *testing.T) {
	const marker = "MARKER-from-comfyui"
	script := happy()
	script["/upload/image"] = []reply{{body: marker}}
	_, srv := newComfy(t, script)
	_, err := newClient(t, srv.URL).upload(context.Background(), []byte("png"))
	if err == nil || !strings.Contains(err.Error(), marker) || strings.Contains(ports.LogError(err).Error(), marker) {
		t.Errorf("error %v, logged as %v", err, ports.LogError(err))
	}
}
