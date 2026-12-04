package syncclient

import (
	"testing"

	"simpledrive/internal/syncproto"
)

func entries(es ...syncproto.Entry) map[string]syncproto.Entry {
	m := map[string]syncproto.Entry{}
	for _, e := range es {
		m[e.Path] = e
	}
	return m
}

func dir(p string) syncproto.Entry     { return syncproto.Entry{Path: p, Dir: true} }
func file(p, h string) syncproto.Entry { return syncproto.Entry{Path: p, Hash: h} }
func never(string) bool                { return false }

// "a/b!x" sorts between "a/b" and "a/b/c", which must not split a/b's delete from its contents.
func TestCollapseIgnoresLookalikeSiblings(t *testing.T) {
	base := entries(dir("a"), dir("a/b"), file("a/b/c", "1"), file("a/b!x", "2"))
	remote := base
	local := entries(dir("a"), file("a/b!x", "2"))
	ops, _ := plan(local, remote, base, never)
	if len(ops) != 1 || ops[0].path != "a/b" || len(ops[0].children) != 1 || ops[0].expect["a/b/c"] != "1" {
		t.Fatalf("want one whole delete of a/b, got %+v", ops)
	}
}

// A folder that gained a file on the other side is not deleted whole.
func TestCollapseKeepsNewArrivals(t *testing.T) {
	base := entries(dir("d"), file("d/old", "1"))
	remote := entries(dir("d"), file("d/old", "1"), file("d/new", "2"))
	local := entries()
	ops, _ := plan(local, remote, base, never)
	kinds := map[string]opKind{}
	for _, o := range ops {
		kinds[o.path] = o.kind
		if len(o.children) > 0 {
			t.Fatalf("collapsed despite a new arrival: %+v", ops)
		}
	}
	if kinds["d/new"] != opDownload || kinds["d/old"] != opRemoteDelete {
		t.Fatalf("got %+v", ops)
	}
}

func TestHeldPathsAreLeftAlone(t *testing.T) {
	base := entries(file("busy.mov", "1"))
	remote := base
	ops, settled := plan(entries(), remote, base, func(p string) bool { return p == "busy.mov" })
	if len(ops) != 0 || len(settled) != 0 {
		t.Fatalf("a held file must be neither deleted nor settled: %+v %v", ops, settled)
	}
}
