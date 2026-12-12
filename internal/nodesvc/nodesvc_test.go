package nodesvc

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The package is a leaf: internal/node, internal/daemon, internal/hubpool and internal/peerlink
// all import it, so it may import nothing but the standard library.
func TestStandardLibraryOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			p := strings.Trim(im.Path.Value, `"`)
			if strings.Contains(strings.SplitN(p, "/", 2)[0], ".") {
				t.Errorf("%s imports %s; nodesvc may import only the standard library", f, p)
			}
		}
	}
	if _, err := os.Stat("nodesvc.go"); err != nil {
		t.Fatal(err)
	}
}

func TestUnavailableHubPool(t *testing.T) {
	var p HubPool = UnavailableHubPool{}
	ctx := context.Background()
	if err := p.Start(ctx, HubPoolConfig{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if v, err := p.Attach(ctx, nil); v != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Attach = %v, %v; want nil, ErrUnavailable", v, err)
	}
	p.Detach("default")
	if err := p.Refresh(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Refresh = %v; want ErrUnavailable", err)
	}
	st := p.Status()
	if st.Available || st.Hubs == nil || len(st.Hubs) != 0 {
		t.Fatalf("Status = %+v; want unavailable with an empty hub list", st)
	}
	if r := p.Relays(); len(r) != 0 {
		t.Fatalf("Relays = %v", r)
	}
	if err := p.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
