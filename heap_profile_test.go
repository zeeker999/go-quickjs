package quickjs_test

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

func TestHeapProfilePublicAPI(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithHeapProfileRate(1024))
	if _, err := rt.EvalFile("app.js", `
function allocateMany() {
  var a = [];
  for (var i = 0; i < 1000; i++) a.push({ v: i, s: "str-" + i });
  return a;
}
var res = allocateMany();
res.length;
`); err != nil {
		rt.Close()
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := rt.WriteHeapProfile(&buf); err != nil {
		rt.Close()
		t.Fatal(err)
	}
	gr, err := gzip.NewReader(&buf)
	if err != nil {
		rt.Close()
		t.Fatalf("invalid gzip stream: %v", err)
	}
	raw, err := io.ReadAll(gr)
	gr.Close()
	if err != nil {
		rt.Close()
		t.Fatal(err)
	}
	for _, want := range []string{"alloc_objects", "alloc_space", "inuse_objects", "inuse_space", "app.js"} {
		if !bytes.Contains(raw, []byte(want)) {
			rt.Close()
			t.Fatalf("pprof output missing %q", want)
		}
	}

	rt.Close()
	if err := rt.WriteHeapProfile(&buf); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("expected ErrClosed on closed runtime, got %v", err)
	}
}
