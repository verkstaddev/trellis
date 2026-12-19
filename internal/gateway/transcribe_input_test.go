package gateway

import (
	"context"
	"runtime"
	"strings"
	"testing"
)

func TestTranscriberInputPlaceholder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell placeholder test uses unix commands")
	}
	tr := NewCommandTranscriber("test -f {input} && echo transcribed-ok", t.TempDir())
	out, err := tr.Transcribe(context.Background(), []byte("fake audio"), "memo.ogg")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if out != "transcribed-ok" {
		t.Errorf("output = %q, want transcribed-ok", out)
	}
}

func TestTranscriberFileAndAppendedPlaceholders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell placeholder test uses unix commands")
	}
	dir := t.TempDir()
	for _, cmd := range []string{
		"test -f {file} && echo yes",
		"sh -c 'test -f \"$1\" && echo yes' _",
	} {
		tr := NewCommandTranscriber(cmd, dir)
		out, err := tr.Transcribe(context.Background(), []byte("audio"), "memo.ogg")
		if err != nil {
			t.Fatalf("%q: %v", cmd, err)
		}
		if strings.TrimSpace(out) != "yes" {
			t.Errorf("%q output = %q", cmd, out)
		}
	}
}
