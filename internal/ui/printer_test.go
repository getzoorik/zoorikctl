package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestQuietKeepsExtraOutOfTheTerminalButInTheLog(t *testing.T) {
	var screen, log bytes.Buffer
	p := New(&screen).Tee(&log).SetQuiet(true)
	p.Plain("shown")
	p.Extra(func() {
		p.Plain("detail")
		p.Raw("raw detail")
	})
	if strings.Contains(screen.String(), "detail") || !strings.Contains(screen.String(), "shown") {
		t.Fatalf("screen = %q", screen.String())
	}
	if !strings.Contains(log.String(), "detail") || !strings.Contains(log.String(), "raw detail") {
		t.Fatalf("log = %q", log.String())
	}
	screen.Reset()
	p.SetQuiet(false).Extra(func() { p.Plain("detail") })
	if !strings.Contains(screen.String(), "detail") {
		t.Fatalf("verbose screen = %q", screen.String())
	}
}
