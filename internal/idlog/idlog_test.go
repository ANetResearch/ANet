package idlog

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

func TestFrom(t *testing.T) {
	if From(context.Background()) != log.Default() || From(nil) != log.Default() { //nolint:staticcheck // nil is part of the contract
		t.Fatal("no logger is the standard logger")
	}
	var buf bytes.Buffer
	l := log.New(&buf, "", 0)
	ctx := WithLogger(context.Background(), l)
	From(ctx).Printf("one line")
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	From(child).Printf("from a child context")
	if got := buf.String(); !strings.Contains(got, "one line") || !strings.Contains(got, "from a child context") {
		t.Fatalf("logged %q", got)
	}
	if WithLogger(ctx, nil) != ctx {
		t.Fatal("a nil logger changed the context")
	}
}
