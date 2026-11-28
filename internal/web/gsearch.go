package web

import (
	"context"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// Global search: GET /search?q=&type=&repo=&page=. Every repo-bound result goes through gVis, the SQL twin of
// repo.Can(viewer, r, Read); keep the two in sync.
const (
	gPerPage = 15
	gCap     = 1000 // counts stop here ("1000+")
	gTimeout = 5 * time.Second
)

var gTypes = []struct{ Key, Label, Icon string }{
	{"repos", "Repositories", "repo"}, {"code", "Code", "code"}, {"symbols", "Symbols", "file-code"},
	{"issues", "Issues", "issue-opened"}, {"mr", "Merge requests", "git-pull-request"}, {"users", "Users", "person"},
}

var repoRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// gQuery is a parsed search string: plain words plus repo:/user:/type:/is: qualifiers.
type gQuery struct {
	Words                   []string
	Repo, User, Type, State string
	Topic                   string // topic:<name> (repos only)
}

func (g gQuery) Text() string { return strings.Join(g.Words, " ") }

func parseGQuery(raw string) gQuery {
	var g gQuery
	for _, tok := range strings.Fields(raw) {
		k, v, ok := strings.Cut(tok, ":")
		k = strings.ToLower(k)
		switch {
		case ok && k == "repo" && repoRe.MatchString(v):
			g.Repo = v
		case ok && k == "user" && user.ValidUsername(v) == nil:
			g.User = v
		case ok && k == "topic" && repo.TopicRe.MatchString(strings.ToLower(v)):
			g.Topic = strings.ToLower(v)
		case ok && k == "type" && (v == "mr" || v == "mrs"):
			g.Type = "mr"
		case ok && k == "type" && (v == "repos" || v == "code" || v == "issues" || v == "users" || v == "symbols"):
			g.Type = v
		case ok && k == "is" && (v == "open" || v == "closed" || v == "merged"):
			g.State = v
		default:
			g.Words = append(g.Words, tok)
		}
	}
	return g
}

type gArgs []any

func (a *gArgs) add(v any) string { *a = append(*a, v); return "$" + strconv.Itoa(len(*a)) }

func likeEsc(s string) string { return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) }

// likes: every word is a case-insensitive substring of expr (trigram-indexed).
func (g gQuery) likes(expr string, a *gArgs) string {
	out := ""
	for _, w := range g.Words {
		out += " AND " + expr + " ILIKE " + a.add("%"+likeEsc(w)+"%")
	}
	return out
}

// longWord: code/symbol search needs one >= 3 char word (trigram index), as in per-repo search.
func (g gQuery) longWord() string {
	for _, w := range g.Words {
		if len(w) >= 3 {
			return w
		}
	}
	return ""
}

// gVis is repo.Can(Read) in SQL, for repos aliased r: public (logged-in, or anonymous when allow_anonymous_read),
// else owner, site admin or collaborator.
func gVis(u *user.User, anonRead bool, a *gArgs) string {
	var id int64
	if u != nil {
		id = u.ID
	}
	vid := a.add(id)
	return fmt.Sprintf(`((r.visibility='public' AND (%s::bigint>0 OR %s::bool)) OR %s::bool OR r.owner_id=%s::bigint OR
		EXISTS (SELECT 1 FROM repo_collaborators c WHERE c.repo_id=r.id AND c.user_id=%s::bigint))`,
		vid, a.add(anonRead), a.add(u != nil && u.IsAdmin()), vid, vid)
}

const (
	gRepoFrom = `repos r JOIN users o ON o.id=r.owner_id`
	gIdxFrom  = gRepoFrom + ` JOIN LATERAL (SELECT i.commit_sha sha FROM index_state i WHERE i.repo_id=r.id AND i.status='done'
		ORDER BY i.finished_at DESC LIMIT 1) cur ON true JOIN commit_files cf ON cf.repo_id=r.id AND cf.commit_sha=cur.sha`
)

// kind builds FROM/WHERE (and the ORDER BY + select list) of one result type; ok=false: nothing to search for.
func (g gQuery) kind(typ string, u *user.User, anonRead bool, a *gArgs) (cols, from, where, order string, ok bool) {
	filters := func() string {
		s := ""
		if g.Repo != "" {
			s += " AND lower(o.username||'/'||r.name)=lower(" + a.add(g.Repo) + ")"
		}
		if g.User != "" {
			s += " AND lower(o.username)=lower(" + a.add(g.User) + ")"
		}
		return s
	}
	switch typ {
	case "repos":
		if len(g.Words) == 0 && g.Repo == "" && g.User == "" && g.Topic == "" {
			return
		}
		topic := ""
		if g.Topic != "" {
			topic = " AND " + a.add(g.Topic) + "=ANY(r.topics)"
		}
		return `o.username, r.name, r.description, r.visibility, r.archived, r.updated_at`, gRepoFrom,
			gVis(u, anonRead, a) + filters() + topic + g.likes(`(r.name||' '||r.description)`, a), `r.updated_at DESC, r.id`, true
	case "code", "symbols":
		w := g.longWord()
		if w == "" {
			return
		}
		if typ == "symbols" {
			return `o.username, r.name, cur.sha, cf.path, s.name, s.kind, s.line`,
				gIdxFrom + ` JOIN blob_symbols s ON s.repo_id=r.id AND s.blob_sha=cf.blob_sha AND s.is_def`,
				gVis(u, anonRead, a) + filters() + g.likes(`s.name`, a), `length(s.name), s.name, o.username, r.name, cf.path, s.line`, true
		}
		return `o.username un, r.name rn, r.id rid, r.updated_at ua, cur.sha sha, cf.path path, f.content content`,
			gIdxFrom + ` JOIN file_content_search f ON f.repo_id=r.id AND f.blob_sha=cf.blob_sha`,
			gVis(u, anonRead, a) + filters() + g.likes(`f.content`, a), `r.updated_at DESC, r.id, cf.path`, true
	case "issues", "mr":
		if len(g.Words) == 0 && g.State == "" && g.Repo == "" && g.User == "" {
			return
		}
		t, n, d, en := "issues i", "i.number", "i.body", "r.issues_enabled"
		extra := ""
		if typ == "mr" {
			t, n, d, en = "merge_requests i", "i.iid", "i.description", "r.merge_requests_enabled"
			extra = " AND i.state<>'pending_review'" // moderation queue is never listed (mr.List)
		} else if g.State == "merged" {
			return
		}
		where := gVis(u, anonRead, a) + " AND " + en + extra + filters()
		if g.State != "" {
			where += " AND i.state=" + a.add(g.State)
		}
		if len(g.Words) > 0 {
			where += " AND i.search @@ plainto_tsquery('english', " + a.add(g.Text()) + ")"
		}
		return `o.username, r.name, ` + n + `, i.title, i.state, left(` + d + `, 300), i.updated_at`,
			gRepoFrom + ` JOIN ` + t + ` ON i.repo_id=r.id`, where, `i.updated_at DESC, i.id`, true
	case "users":
		if len(g.Words) == 0 || (u == nil && !anonRead) {
			return
		}
		return `u.username`, `users u`, `NOT u.disabled` + g.likes(`u.username`, a), `u.username`, true
	}
	return
}

type (
	gRepo struct {
		Owner, Name, Desc, Vis string
		Archived               bool
		Updated                time.Time
	}
	gCode struct {
		Owner, Name, Path, URL string
		Lines                  []gLine
	}
	gLine struct {
		N    int
		Text template.HTML
		URL  string
	}
	gSym struct {
		Owner, Name, Sym, Kind, Path, URL string
		Line                              int
	}
	gIssue struct {
		Owner, Name, Title, State, URL string
		N                              int64
		Snip                           template.HTML
		Updated                        time.Time
	}
)

// markWords HTML-escapes text and wraps every occurrence of any word in <mark>.
func markWords(text string, words []string) template.HTML {
	lt := strings.ToLower(text)
	if len(lt) != len(text) {
		return template.HTML(template.HTMLEscapeString(text))
	}
	type span struct{ a, b int }
	var sp []span
	for _, w := range words {
		lw := strings.ToLower(w)
		if len(lw) != len(w) || lw == "" {
			continue
		}
		for off := 0; ; {
			i := strings.Index(lt[off:], lw)
			if i < 0 {
				break
			}
			sp = append(sp, span{off + i, off + i + len(lw)})
			off += i + len(lw)
		}
	}
	sort.Slice(sp, func(i, j int) bool { return sp[i].a < sp[j].a })
	var merged []span
	for _, s := range sp {
		if n := len(merged); n > 0 && s.a <= merged[n-1].b {
			merged[n-1].b = max(merged[n-1].b, s.b)
		} else {
			merged = append(merged, s)
		}
	}
	var b strings.Builder
	pos := 0
	for _, s := range merged {
		b.WriteString(template.HTMLEscapeString(text[pos:s.a]) + "<mark>" + template.HTMLEscapeString(text[s.a:s.b]) + "</mark>")
		pos = s.b
	}
	b.WriteString(template.HTMLEscapeString(text[pos:]))
	return template.HTML(b.String())
}

// gCounts runs all six counts in one statement (bounded at gCap each).
func (s *Server) gCounts(ctx context.Context, g gQuery, u *user.User, anonRead bool) (map[string]int, error) {
	var a gArgs
	var parts []string
	for _, t := range gTypes {
		_, from, where, _, ok := g.kind(t.Key, u, anonRead, &a)
		if !ok {
			parts = append(parts, "0")
			continue
		}
		parts = append(parts, fmt.Sprintf("(SELECT count(*) FROM (SELECT 1 FROM %s WHERE %s LIMIT %d) x)", from, where, gCap))
	}
	vals := make([]int, len(gTypes))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := s.Pool.QueryRow(ctx, "SELECT "+strings.Join(parts, ", "), a...).Scan(ptrs...); err != nil {
		return nil, err
	}
	out := map[string]int{}
	for i, t := range gTypes {
		out[t.Key] = vals[i]
	}
	return out, nil
}

// gResults runs the page query of one type; it returns the rows as one of the g* slices (anything) and whether more exist.
func (s *Server) gResults(ctx context.Context, g gQuery, typ string, page int, u *user.User, anonRead bool) (any, bool, error) {
	var a gArgs
	cols, from, where, order, ok := g.kind(typ, u, anonRead, &a)
	if !ok {
		return nil, false, nil
	}
	lim := fmt.Sprintf("LIMIT %d OFFSET %d", gPerPage+1, (page-1)*gPerPage) // ints: safe to inline
	q := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s %s", cols, from, where, order, lim)
	if typ == "code" {
		pat := a.add("%" + likeEsc(g.longWord()) + "%")
		q = fmt.Sprintf(`WITH hit AS (SELECT %s FROM %s WHERE %s ORDER BY %s %s)
			SELECT h.un, h.rn, h.sha, h.path, l.n, left(l.t, 300) FROM hit h CROSS JOIN LATERAL
			(SELECT x.t, x.n FROM regexp_split_to_table(h.content, E'\n') WITH ORDINALITY AS x(t, n) WHERE x.t ILIKE %s LIMIT 3) l
			ORDER BY h.ua DESC, h.rid, h.path, l.n`, cols, from, where, order, lim, pat)
	}
	rows, err := s.Pool.Query(ctx, q, a...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var repos []gRepo
	var code []gCode
	var syms []gSym
	var iss []gIssue
	var users []string
	for rows.Next() {
		switch typ {
		case "repos":
			var r gRepo
			err = rows.Scan(&r.Owner, &r.Name, &r.Desc, &r.Vis, &r.Archived, &r.Updated)
			repos = append(repos, r)
		case "code":
			var o, n, sha, p, t string
			var ln int
			if err = rows.Scan(&o, &n, &sha, &p, &ln, &t); err == nil {
				if len(code) == 0 || code[len(code)-1].Path != p || code[len(code)-1].Owner != o || code[len(code)-1].Name != n {
					code = append(code, gCode{Owner: o, Name: n, Path: p, URL: blobURL("/"+o+"/"+n, sha, p, 0)})
				}
				c := &code[len(code)-1]
				c.Lines = append(c.Lines, gLine{ln, markWords(strings.TrimSpace(t), g.Words), blobURL("/"+o+"/"+n, sha, p, ln)})
			}
		case "symbols":
			var h gSym
			var sha string
			if err = rows.Scan(&h.Owner, &h.Name, &sha, &h.Path, &h.Sym, &h.Kind, &h.Line); err == nil {
				h.URL = blobURL("/"+h.Owner+"/"+h.Name, sha, h.Path, h.Line)
				syms = append(syms, h)
			}
		case "issues", "mr":
			var h gIssue
			var snip string
			if err = rows.Scan(&h.Owner, &h.Name, &h.N, &h.Title, &h.State, &snip, &h.Updated); err == nil {
				seg := "/issues/"
				if typ == "mr" {
					seg = "/merge_requests/"
				}
				h.URL = "/" + h.Owner + "/" + h.Name + seg + strconv.FormatInt(h.N, 10)
				h.Snip = markWords(strings.Join(strings.Fields(snip), " "), g.Words)
				iss = append(iss, h)
			}
		case "users":
			var n string
			err = rows.Scan(&n)
			users = append(users, n)
		}
		if err != nil {
			return nil, false, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	switch typ {
	case "repos":
		return cut(repos)
	case "code":
		return cut(code)
	case "symbols":
		return cut(syms)
	case "users":
		return cut(users)
	}
	return cut(iss)
}

func cut[T any](x []T) (any, bool, error) {
	if len(x) > gPerPage {
		return x[:gPerPage], true, nil
	}
	return x, false, nil
}

func (s *Server) globalSearch(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r.Context())
	if u == nil && !s.limit.Allow("gsearch:"+s.ClientIP(r)) {
		http.Error(w, "too many searches, slow down", http.StatusTooManyRequests)
		return
	}
	qv := r.URL.Query()
	raw := strings.TrimSpace(qv.Get("q"))
	if len(raw) > 200 {
		raw = raw[:200]
	}
	g := parseGQuery(raw)
	if g.Repo == "" && repoRe.MatchString(qv.Get("repo")) {
		g.Repo = qv.Get("repo")
	}
	page, _ := strconv.Atoi(qv.Get("page"))
	page = min(max(page, 1), 50)
	ctx, cancel := context.WithTimeout(r.Context(), gTimeout)
	defer cancel()
	var anonRead bool
	if err := s.Pool.QueryRow(ctx, `SELECT COALESCE((SELECT value='true' FROM settings WHERE key='allow_anonymous_read'), false)`).Scan(&anonRead); err != nil {
		s.Fail(w, r, err)
		return
	}
	d := map[string]any{"Q": raw, "Repo": g.Repo, "Types": gTypes, "Page": page, "Anon": u == nil && !anonRead}
	typ := g.Type
	if typ == "" {
		typ = qv.Get("type")
	}
	if u == nil && !anonRead {
		d["Counts"], d["Type"] = map[string]int{}, "repos"
		s.Render(w, r, 200, "gsearch", Page{Title: "Search", Data: d})
		return
	}
	counts, err := s.gCounts(ctx, g, u, anonRead)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	valid := false
	for _, t := range gTypes {
		valid = valid || t.Key == typ
	}
	if !valid {
		typ = "repos"
		if g.Repo != "" && counts["code"] > 0 {
			typ = "code"
		} else {
			for _, t := range gTypes {
				if counts[t.Key] > 0 {
					typ = t.Key
					break
				}
			}
		}
	}
	res, more, err := s.gResults(ctx, g, typ, page, u, anonRead)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	link := func(t string, p int) string {
		v := url.Values{"q": {raw}, "type": {t}}
		if g.Repo != "" {
			v.Set("repo", g.Repo)
		}
		if p > 1 {
			v.Set("page", strconv.Itoa(p))
		}
		return "/search?" + v.Encode()
	}
	tabs := make([]map[string]any, len(gTypes))
	for i, t := range gTypes {
		n := strconv.Itoa(counts[t.Key])
		if counts[t.Key] >= gCap {
			n += "+"
		}
		tabs[i] = map[string]any{"Label": t.Label, "Icon": t.Icon, "Count": n, "URL": link(t.Key, 1), "Sel": t.Key == typ}
	}
	d["Type"], d["Tabs"], d["Res"], d["Counts"], d["Empty"] = typ, tabs, res, counts, raw == "" && g.Repo == ""
	d["Words"], d["Short"] = g.Words, (typ == "code" || typ == "symbols") && g.longWord() == "" && raw != ""
	if page > 1 {
		d["Prev"] = link(typ, page-1)
	}
	if more {
		d["Next"] = link(typ, page+1)
	}
	s.Render(w, r, 200, "gsearch", Page{Title: "Search", Data: d})
}
