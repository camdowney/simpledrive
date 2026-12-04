package syncclient

import (
	"sort"
	"strings"

	"simpledrive/internal/syncproto"
)

type opKind int

const (
	opDownload     opKind = iota // remote file -> local path
	opUpload                     // local file -> remote path, over base
	opLocalMkdir                 // remote folder appears locally
	opRemoteMkdir                // local folder appears remotely
	opLocalDelete                // into the desktop trash
	opRemoteDelete               // into the server's trash
	opLocalMove                  // a remote rename, replayed locally
	opRemoteMove                 // a local rename, replayed remotely; also moves a remote file aside
	opConflict                   // local file renamed aside, then the remote version downloaded
)

func (k opKind) String() string {
	return [...]string{"download", "upload", "mkdir local", "mkdir remote", "delete local",
		"delete remote", "move local", "move remote", "conflict"}[k]
}

type op struct {
	kind   opKind
	path   string
	to     string // move target
	local  *syncproto.Entry
	remote *syncproto.Entry
	base   string // remote precondition: hash, DirMarker, or "" for nothing

	// A whole-folder delete: what must still be under path, and the per-item ops to fall back on.
	expect   map[string]string
	children []op
}

// kindOf reduces an entry to what the comparison needs: absent, a folder, or a file's hash.
func kindOf(e *syncproto.Entry) string {
	switch {
	case e == nil:
		return ""
	case e.Dir:
		return syncproto.DirMarker
	}
	return "#" + e.Hash
}

func same(a, b *syncproto.Entry) bool { return kindOf(a) == kindOf(b) }

func remoteBase(r *syncproto.Entry) string {
	switch {
	case r == nil:
		return ""
	case r.Dir:
		return syncproto.DirMarker
	}
	return r.Hash
}

func ptr(m map[string]syncproto.Entry, p string) *syncproto.Entry {
	if e, ok := m[p]; ok {
		return &e
	}
	return nil
}

// settled lists paths where both sides already agree, for the caller to record as the new base.
func plan(local, remote, base map[string]syncproto.Entry, hold func(string) bool) (ops []op, settled []string) {
	paths := map[string]bool{}
	for _, m := range []map[string]syncproto.Entry{local, remote, base} {
		for p := range m {
			if !hold(p) {
				paths[p] = true
			}
		}
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)

	for _, p := range sorted {
		l, r, b := ptr(local, p), ptr(remote, p), ptr(base, p)
		switch {
		case same(l, r):
			settled = append(settled, p)

		case same(l, b): // only the remote side changed
			switch {
			case r == nil:
				ops = append(ops, op{kind: opLocalDelete, path: p, local: l})
			case l != nil && l.Dir != r.Dir:
				// A type change goes in two passes: the delete now, the create once base is clear.
				ops = append(ops, op{kind: opLocalDelete, path: p, local: l})
			case r.Dir:
				ops = append(ops, op{kind: opLocalMkdir, path: p, remote: r})
			default:
				ops = append(ops, op{kind: opDownload, path: p, local: l, remote: r})
			}

		case same(r, b): // only the local side changed
			switch {
			case l == nil:
				ops = append(ops, op{kind: opRemoteDelete, path: p, remote: r, base: remoteBase(r)})
			case r != nil && l.Dir != r.Dir:
				ops = append(ops, op{kind: opRemoteDelete, path: p, remote: r, base: remoteBase(r)})
			case l.Dir:
				ops = append(ops, op{kind: opRemoteMkdir, path: p, local: l})
			default:
				ops = append(ops, op{kind: opUpload, path: p, local: l, remote: r, base: remoteBase(r)})
			}

		default: // both changed, differently; an edit always beats a delete
			switch {
			case l == nil && r.Dir:
				ops = append(ops, op{kind: opLocalMkdir, path: p, remote: r})
			case l == nil:
				ops = append(ops, op{kind: opDownload, path: p, remote: r})
			case r == nil && l.Dir:
				ops = append(ops, op{kind: opRemoteMkdir, path: p, local: l})
			case r == nil:
				ops = append(ops, op{kind: opUpload, path: p, local: l})
			case !l.Dir && !r.Dir:
				ops = append(ops, op{kind: opConflict, path: p, local: l, remote: r})
			case !l.Dir:
				// Local file, remote folder: the file steps aside and the folder comes down next pass.
				ops = append(ops, op{kind: opConflict, path: p, local: l})
			default:
				// Local folder, remote file: the remote file steps aside the same way.
				ops = append(ops, op{kind: opRemoteMove, path: p, remote: r, base: r.Hash})
			}
		}
	}
	ops = pairRenames(ops)
	ops = collapseDeletes(ops, local, remote)
	return ops, settled
}

// A delete plus a create of the same bytes becomes a move, so a rename costs no transfer.
func pairRenames(ops []op) []op {
	remoteDel := map[string][]int{} // hash -> indexes of file deletes on the remote
	localDel := map[string][]int{}
	for i, o := range ops {
		switch {
		case o.kind == opRemoteDelete && o.remote != nil && !o.remote.Dir:
			remoteDel[o.remote.Hash] = append(remoteDel[o.remote.Hash], i)
		case o.kind == opLocalDelete && o.local != nil && !o.local.Dir:
			localDel[o.local.Hash] = append(localDel[o.local.Hash], i)
		}
	}
	drop := map[int]bool{}
	for i := range ops {
		o := &ops[i]
		switch {
		case o.kind == opUpload && o.remote == nil && o.base == "":
			if js := remoteDel[o.local.Hash]; len(js) > 0 {
				j := js[0]
				remoteDel[o.local.Hash] = js[1:]
				d := ops[j]
				*o = op{kind: opRemoteMove, path: d.path, to: o.path, local: o.local, remote: d.remote, base: d.base}
				drop[j] = true
			}
		case o.kind == opDownload && o.local == nil:
			if js := localDel[o.remote.Hash]; len(js) > 0 {
				j := js[0]
				localDel[o.remote.Hash] = js[1:]
				d := ops[j]
				*o = op{kind: opLocalMove, path: d.path, to: o.path, local: d.local, remote: o.remote}
				drop[j] = true
			}
		}
	}
	out := ops[:0]
	for i, o := range ops {
		if !drop[i] {
			out = append(out, o)
		}
	}
	return out
}

// One delete per folder, so the other side's trash holds the folder whole, not loose files.
func collapseDeletes(ops []op, local, remote map[string]syncproto.Entry) []op {
	var dirs []int
	for i, o := range ops {
		if (o.kind == opRemoteDelete && o.remote != nil && o.remote.Dir) ||
			(o.kind == opLocalDelete && o.local != nil && o.local.Dir) {
			dirs = append(dirs, i)
		}
	}
	// Shallowest first, so a deleted folder swallows its deleted subfolders.
	sort.Slice(dirs, func(a, b int) bool {
		return strings.Count(ops[dirs[a]].path, "/") < strings.Count(ops[dirs[b]].path, "/")
	})
	consumed := map[int]bool{}
	for _, i := range dirs {
		if consumed[i] {
			continue
		}
		o := &ops[i]
		o.expect = map[string]string{}
		var kids []int
		whole := true
		for k := range ops {
			if k != i && !consumed[k] && syncproto.Under(ops[k].path, o.path) {
				kids = append(kids, k)
				if ops[k].kind != o.kind {
					whole = false
				}
			}
		}
		side := remote
		if o.kind == opLocalDelete {
			side = local
		}
		// Anything on that side under the folder with no delete of its own must survive.
		n := 0
		for p := range side {
			if syncproto.Under(p, o.path) {
				n++
			}
		}
		if !whole || n != len(kids) {
			continue
		}
		for _, k := range kids {
			kid := ops[k]
			e := kid.remote
			if o.kind == opLocalDelete {
				e = kid.local
			}
			o.expect[kid.path] = remoteBase(e)
			kid.expect, kid.children = map[string]string{}, nil
			o.children = append(o.children, kid)
			consumed[k] = true
		}
	}
	out := ops[:0]
	for i, o := range ops {
		if !consumed[i] {
			out = append(out, o)
		}
	}
	return out
}

// Renames first, to find their sources; deletes last and deepest first, to empty folders.
func phase(o op) int {
	switch o.kind {
	case opLocalMove, opRemoteMove:
		return 0
	case opLocalMkdir, opRemoteMkdir:
		return 1
	case opLocalDelete, opRemoteDelete:
		return 3
	}
	return 2
}

func orderOps(ops []op) {
	sort.SliceStable(ops, func(i, j int) bool {
		pi, pj := phase(ops[i]), phase(ops[j])
		if pi != pj {
			return pi < pj
		}
		if pi == 3 {
			return ops[i].path > ops[j].path
		}
		return ops[i].path < ops[j].path
	})
}
