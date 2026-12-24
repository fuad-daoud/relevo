package store

import (
	"strings"
	"testing"
	"time"
)

const oldRecord = `{"name":"api","cwd":"/w/api","round":2,"state":"active","builder":{"kind":"claude","mode":"headless","stream_offset":7,"pid":42},
	"planner":{"kind":"claude","session_id":"s-1"},"feature":"stores","created_at":"2026-10-01T09:00:00Z",
	"progress":{"tree":"t1","sampled_at":"2026-10-01T09:01:00Z","cpu_ticks":5}}`

func TestFromOldRecord(t *testing.T) {
	at := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		overlay  string
		archived bool
		offset   int64
		check    func(Binding) bool
	}{
		"no overlay":      {offset: 7, check: func(b Binding) bool { return b.Progress.CPUTicks == 5 && !b.Archived }},
		"archived":        {archived: true, offset: 7, check: func(b Binding) bool { return b.Archived }},
		"a silent field":  {overlay: `{"stream_offset":9}`, offset: 9, check: func(b Binding) bool { return b.Progress.CPUTicks == 5 && b.Serve == nil }},
		"an older cursor": {overlay: `{}`, offset: 0, check: func(b Binding) bool { return b.ViewedAt == nil }},
		"every field": {overlay: `{"stream_offset":9,"remote_live":{},"remote_status":"running","remote_unreachable_since":"2026-10-02T09:00:00Z",
			"viewed_at":"2026-10-02T09:00:00Z","serve_last_seen":"2026-10-02T09:00:00Z","clocks":{"sampled_at":"2026-10-02T09:00:00Z","cpu_ticks":8}}`,
			offset: 9, check: func(b Binding) bool {
				return b.Builder.RemoteLive != nil && b.Builder.RemoteStatus == "running" && b.RemoteUnreachableSince.Equal(at) && b.ViewedAt.Equal(at) &&
					b.Serve.LastSeen.Equal(at) && b.Progress.SampledAt.Equal(at) && b.Progress.CPUTicks == 8 && b.Progress.Tree == "t1"
			}},
	} {
		t.Run(name, func(t *testing.T) {
			var overlay []byte
			if tc.overlay != "" {
				overlay = []byte(tc.overlay)
			}
			got, err := FromOldRecord([]byte(oldRecord), overlay, tc.archived)
			if err != nil {
				t.Fatal(err)
			}
			if b := got.Binding; b.Builder.StreamOffset != tc.offset || b.Builder.PID != 42 || !tc.check(b) {
				t.Errorf("the binding is %+v", b)
			}
			if strings.Contains(got.Doc, `"pid"`) || strings.Contains(got.Doc, "/w/api") || !strings.Contains(got.Local, `"pid":42`) {
				t.Errorf("shared %s and local %s", got.Doc, got.Local)
			}
			if strings.Contains(got.Doc, `"archived":true`) != tc.archived {
				t.Errorf("shared %s, archived %v", got.Doc, tc.archived)
			}
			if got.Live == "" {
				t.Error("the clocks are in no live document")
			}
		})
	}
}

func TestFromOldRecordWithNothingLive(t *testing.T) {
	got, err := FromOldRecord([]byte(`{"name":"api"}`), nil, false)
	if err != nil || got.Live != "" {
		t.Errorf("live = %q, %v", got.Live, err)
	}
}

func TestFromOldRecordThatCannotBeRead(t *testing.T) {
	if _, err := FromOldRecord([]byte(`[`), nil, false); err == nil {
		t.Error("a broken record is taken")
	}
	if _, err := FromOldRecord([]byte(oldRecord), []byte(`[`), false); err == nil || !strings.Contains(err.Error(), `"api"`) {
		t.Errorf("a broken overlay: %v", err)
	}
}
