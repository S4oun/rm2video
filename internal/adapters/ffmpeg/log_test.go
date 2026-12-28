package ffmpeg

import (
	"context"
	"testing"
	"time"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/ports"
)

func TestLogsEncode(t *testing.T) {
	requireFFmpeg(t)
	for _, tc := range []struct {
		name  string
		audio []byte
		ok    bool
	}{{"success", wavBytes(t, 24000, 0.2), true}, {"broken audio", []byte("not a wav"), false}} {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			req := sampleRequest(t)
			req.Shots[0].Lines = []ports.AssembleLine{{Audio: tc.audio}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, err := (Assembler{Logger: rec.Logger()}).Assemble(ctx, req)
			if (err == nil) != tc.ok {
				t.Fatalf("error %v, want success = %v", err, tc.ok)
			}
			got := rec.Records("ffmpeg exited")
			if len(got) != 1 || got[0].Str("provider") != provider || got[0].Attrs["duration"].Duration() <= 0 ||
				(got[0].Attrs["exit_code"].Int64() == 0) != tc.ok || got[0].Attrs["shots"].Int64() != 1 {
				t.Errorf("got %v", got)
			}
		})
	}
}
