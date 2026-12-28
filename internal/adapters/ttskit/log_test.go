package ttskit_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/adapters/ttskit/ttstest"
	"rm2video/internal/ports"
)

// Every try leaves one record; only a try that will be repeated says so.
func TestRetryLogsEveryTry(t *testing.T) {
	type try struct {
		level slog.Level
		retry string // empty on success
	}
	tests := []struct {
		name    string
		answers []ttstest.Answer
		want    []try
	}{
		{"success", []ttstest.Answer{audioOK}, []try{{slog.LevelDebug, ""}}},
		{"rate limit, then success", []ttstest.Answer{text(429, "slow down"), audioOK},
			[]try{{slog.LevelWarn, "true"}, {slog.LevelDebug, ""}}},
		{"server error every time", []ttstest.Answer{text(500, "boom")},
			[]try{{slog.LevelWarn, "true"}, {slog.LevelWarn, "true"}, {slog.LevelWarn, "false"}}},
		{"bad request is final", []ttstest.Answer{text(400, "no")}, []try{{slog.LevelWarn, "false"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			rep := ttstest.New(t, tc.answers...)
			_, err := fast.WithLogger(rec.Logger()).Do(context.Background(), http.DefaultClient, "prov", post(rep.URL))
			got := rec.Records("")
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %d records", got, len(tc.want))
			}
			for i, want := range tc.want {
				r := got[i]
				if r.Level != want.level || r.Str("retry") != want.retry || r.Has("error") != (want.retry != "") ||
					r.Str("provider") != "prov" || r.Attrs["attempt"].Int64() != int64(i+1) || !r.Has("duration") {
					t.Errorf("try %d: %v, want %+v", i+1, r, want)
				}
			}
			if last := got[len(got)-1]; (err != nil) != last.Has("error") {
				t.Errorf("call error %v, last record %v", err, last)
			}
		})
	}
}

// An error body may echo the line that was sent. It stays in the error and
// out of the log.
func TestRetryDoesNotLogTheBody(t *testing.T) {
	const marker = "MARKER-from-the-body"
	for _, status := range []int{400, 500} {
		var rec logtest.Recorder
		rep := ttstest.New(t, text(status, marker))
		_, err := fast.WithLogger(rec.Logger()).Do(context.Background(), http.DefaultClient, "prov", post(rep.URL))
		if err == nil || !strings.Contains(err.Error(), marker) {
			t.Errorf("%d: error %v does not quote the body", status, err)
		}
		if got := ports.LogError(err).Error(); strings.Contains(got, marker) {
			t.Errorf("%d: the caller would log %q", status, got)
		}
		for _, r := range rec.Records("") {
			if strings.Contains(r.String(), marker) || !strings.Contains(r.Str("error"), fmt.Sprintf("prov: HTTP %d", status)) {
				t.Errorf("%d: record %v", status, r)
			}
		}
	}
}
