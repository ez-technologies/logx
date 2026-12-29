package logx_test

import (
	"context"
	"log/slog"
	"os"

	"github.com/ez-technologies/logx"
)

func ExampleInto() {
	// Drop the time so the output is the same on every run.
	h := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
	ctx := logx.Into(context.Background(), slog.New(h).With("job", "nightly"))

	logx.From(ctx).Info("started")
	// Output: level=INFO msg=started job=nightly
}
