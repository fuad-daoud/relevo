package convert

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// The frames in testdata/codec were written once by klauspost/compress v1.18.4
// through zstdEncoder. Rewriting them with a newer version would make the test
// below prove nothing, so there is no update flag; the bodies they decode to are
// rebuilt here instead of being stored beside them.
var earlierFrames = []struct {
	file string
	body func() []byte
}{
	{"short.zst", shortBody},
	{"text-1mb.zst", textBody},
	// encodeColumn keeps a body like this plain. Its frame is here because
	// compressible values can also hold uncompressed blocks.
	{"incompressible.zst", incompressibleBody},
}

func shortBody() []byte {
	return []byte("ok internal/db\nok internal/store\nok internal/relevo\nok internal/harness\n")
}

// textBody is 1 MiB of log lines: long enough to span several zstd blocks, and
// varied enough that literals and matches of many lengths all appear.
func textBody() []byte {
	const size = 1 << 20
	verbs := []string{"read", "edited", "tested", "searched", "committed"}
	files := []string{
		"internal/db/codec.go", "internal/relevo/daemon.go",
		"cmd/relevo/main.go", "docs/runbook.md", "Makefile",
	}
	r := rand.New(rand.NewSource(1))
	var b bytes.Buffer
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, `{"seq":%d,"type":"tool_result","verb":%q,"file":%q,"line":%d,"message":"the runner finished this step and moved on to the next one"}`+"\n",
			i, verbs[r.Intn(len(verbs))], files[r.Intn(len(files))], r.Intn(2000))
	}
	return b.Bytes()[:size]
}

func incompressibleBody() []byte {
	r := rand.New(rand.NewSource(2))
	body := make([]byte, 8<<10)
	for i := range body {
		body[i] = byte(r.Intn(256))
	}
	return body
}

func TestCodecReadsBodiesWrittenByAnEarlierEncoder(t *testing.T) {
	for _, f := range earlierFrames {
		t.Run(f.file, func(t *testing.T) {
			frame, err := os.ReadFile(filepath.Join("testdata", "codec", f.file))
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeColumn(frame, codecZstd)
			if err != nil {
				t.Fatalf("decodeColumn: %v", err)
			}
			if want := f.body(); !bytes.Equal(got, want) {
				t.Errorf("decoded %d bytes that differ from the %d byte original", len(got), len(want))
			}
		})
	}
}
