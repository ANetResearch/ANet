package safego

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

type testOwner struct {
	name string
	mu   sync.Mutex
	got  []Record
	ch   chan Record
}

func newOwner(name string) *testOwner { return &testOwner{name: name, ch: make(chan Record, 4)} }

func (o *testOwner) OwnerName() string { return o.name }

func (o *testOwner) Panicked(r Record) {
	o.mu.Lock()
	o.got = append(o.got, r)
	o.mu.Unlock()
	o.ch <- r
}

func TestGoReportsAPanicToItsOwner(t *testing.T) {
	a, b := newOwner("alpha"), newOwner("beta")
	ctxA := WithOwner(context.Background(), a)
	ctxB, cancel := context.WithCancel(WithOwner(context.Background(), b))
	cancel() // a cancelled context still carries its owner
	Go(ctxA, "test.boom", func() { panic("boom in alpha") })
	done := make(chan struct{})
	Go(ctxB, "test.fine", func() { close(done) })
	select {
	case r := <-a.ch:
		if r.Owner != "alpha" || r.Goroutine != "test.boom" || r.Value != "boom in alpha" {
			t.Fatalf("record %+v", r)
		}
		if !strings.Contains(r.Stack, "safego_test.go") || r.At.IsZero() {
			t.Fatalf("record without stack or time: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the owner was not told")
	}
	<-done
	if len(b.got) != 0 {
		t.Fatalf("beta got %v", b.got)
	}
	found := false
	for _, r := range Recent() {
		found = found || r.Goroutine == "test.boom"
	}
	if !found {
		t.Fatal("Recent does not hold the panic")
	}
}

func TestRunRecoversOnTheCallingGoroutine(t *testing.T) {
	o := newOwner("node")
	ctx := WithOwner(context.Background(), o)
	if ok := Run(ctx, "test.run", func() { panic(42) }); ok {
		t.Fatal("Run reported success for a panic")
	}
	if r := <-o.ch; r.Value != "42" || r.Owner != "node" {
		t.Fatalf("record %+v", r)
	}
	if ok := Run(ctx, "test.run", func() {}); !ok {
		t.Fatal("Run reported a panic for a normal return")
	}
}

func TestRecordIsBounded(t *testing.T) {
	o := newOwner("x")
	Run(WithOwner(context.Background(), o), "big", func() { panic(strings.Repeat("v", 3*MaxValue)) })
	r := <-o.ch
	if len(r.Value) != MaxValue || len(r.Stack) > MaxStack {
		t.Fatalf("value %d stack %d bytes", len(r.Value), len(r.Stack))
	}
	for i := 0; i < 2*keep; i++ {
		remember(Record{Goroutine: "fill"})
	}
	if n := len(Recent()); n != keep {
		t.Fatalf("Recent holds %d records; want %d", n, keep)
	}
}

func TestOwnerOfNil(t *testing.T) {
	//lint:ignore SA1012 OwnerOf accepts a nil context
	if OwnerOf(nil) != nil || OwnerOf(context.Background()) != nil { //nolint:staticcheck
		t.Fatal("an owner without WithOwner")
	}
}

// Without an owner the panic ends the process, as a bare go statement's would.
func TestGoWithoutOwnerEndsTheProcess(t *testing.T) {
	if os.Getenv("SAFEGO_CHILD") == "1" {
		Go(context.Background(), "orphan", func() { panic("orphan panic") })
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGoWithoutOwnerEndsTheProcess$")
	cmd.Env = append(os.Environ(), "SAFEGO_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the child exited normally:\n%s", out)
	}
	if !strings.Contains(string(out), "orphan panic") {
		t.Fatalf("the child's output does not name the panic:\n%s", out)
	}
}
