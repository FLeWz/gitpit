package web

import (
	"net/http"
	"strings"

	"gitpit/internal/git"
)

// splitRow pairs removed and added lines side by side for the split diff view.
type splitRow struct{ L, R *git.DiffLine }

func splitRows(h git.Hunk) []splitRow {
	var rows []splitRow
	var dels, adds []*git.DiffLine
	flush := func() {
		for i := 0; i < max(len(dels), len(adds)); i++ {
			var row splitRow
			if i < len(dels) {
				row.L = dels[i]
			}
			if i < len(adds) {
				row.R = adds[i]
			}
			rows = append(rows, row)
		}
		dels, adds = nil, nil
	}
	for i := range h.Lines {
		l := &h.Lines[i]
		switch l.Kind {
		case '-':
			dels = append(dels, l)
		case '+':
			adds = append(adds, l)
		default:
			flush()
			rows = append(rows, splitRow{l, l})
		}
	}
	flush()
	return rows
}

type diffView struct {
	git.FileDiff
	Rows [][]splitRow // per hunk; only filled in split mode
}

func diffViews(fs []git.FileDiff, split bool) []diffView {
	out := make([]diffView, len(fs))
	for i, f := range fs {
		out[i].FileDiff = f
		if split {
			for _, h := range f.Hunks {
				out[i].Rows = append(out[i].Rows, splitRows(h))
			}
		}
	}
	return out
}

func (s *Server) commit(w http.ResponseWriter, r *http.Request) {
	b := s.plainCtx(r)
	sha, err := b.g.ResolveRef(r.Context(), r.PathValue("sha"))
	if err != nil {
		b.fail(w, r, err)
		return
	}
	c, err := b.g.Commit(r.Context(), sha)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	fs, err := b.g.CommitDiff(r.Context(), sha)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	b.ref = sha
	split := r.URL.Query().Get("view") == "split"
	_, body, _ := strings.Cut(c.Message, "\n")
	d := b.page(r, "commits", map[string]any{"Commit": c, "Body": strings.TrimSpace(body), "Files": diffViews(fs, split),
		"Split": split, "Self": b.base + "/commit/" + sha, "MaxLines": git.MaxDiffLines})
	s.Render(w, r, 200, "browse_commit", Page{Title: c.Subject() + " · " + b.rp.Owner + "/" + b.rp.Name, Data: d})
}

func (s *Server) compareForm(w http.ResponseWriter, r *http.Request) {
	b := s.plainCtx(r)
	a, c := r.URL.Query().Get("a"), r.URL.Query().Get("b")
	if a != "" && c != "" {
		http.Redirect(w, r, b.base+"/compare/"+escPath(a)+"..."+escPath(c), http.StatusSeeOther)
		return
	}
	b.ref = b.rp.DefaultBranch
	s.Render(w, r, 200, "browse_compare", Page{Title: "Compare", Data: b.page(r, "compare", nil)})
}

func (s *Server) compare(w http.ResponseWriter, r *http.Request) {
	b := s.plainCtx(r)
	x, y, ok := strings.Cut(r.PathValue("spec"), "...")
	if !ok {
		s.NotFound(w, r)
		return
	}
	ctx := r.Context()
	sa, err1 := b.g.ResolveRef(ctx, x)
	sb, err2 := b.g.ResolveRef(ctx, y)
	if err1 != nil || err2 != nil {
		s.NotFound(w, r)
		return
	}
	base, err := b.g.MergeBase(ctx, sa, sb)
	if err != nil {
		base = sa // unrelated histories: plain two-dot diff
	}
	fs, err := b.g.Diff(ctx, base, sb)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	b.ref = y
	split := r.URL.Query().Get("view") == "split"
	d := b.page(r, "compare", map[string]any{"A": x, "B": y, "MergeBase": base, "Files": diffViews(fs, split), "Split": split,
		"Self": b.base + "/compare/" + escPath(x) + "..." + escPath(y), "MaxLines": git.MaxDiffLines})
	s.Render(w, r, 200, "browse_compare", Page{Title: x + "..." + y, Data: d})
}

// plainCtx is a bctx without ref resolution, for routes that resolve their own revisions.
func (s *Server) plainCtx(r *http.Request) *bctx {
	rp := RepoFrom(r)
	b := &bctx{s: s, rp: rp, g: s.Repos.Git(rp), base: "/" + rp.Owner + "/" + rp.Name}
	b.refs, _ = b.g.Refs(r.Context())
	return b
}
