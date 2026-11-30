package cli

import (
	"bufio"
	"context"
	"io"
	"strings"
)

func readAnswer(ctx context.Context, in io.Reader) (string, error) {
	if in == nil {
		return "", io.EOF
	}
	type line struct {
		text string
		err  error
	}
	// A read from a terminal cannot be interrupted, so on cancellation this goroutine stays
	// blocked until input arrives or the process exits, which for a CLI follows right after.
	// The buffered channel lets it finish without a receiver.
	answered := make(chan line, 1)
	go func() {
		text, err := bufio.NewReader(in).ReadString('\n')
		if err == io.EOF && text != "" {
			err = nil
		}
		answered <- line{text: strings.TrimSpace(text), err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case got := <-answered:
		return got.text, got.err
	}
}
