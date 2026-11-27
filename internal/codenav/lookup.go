package codenav

import (
	"context"
	"path"
	"sort"
	"strings"
	"time"
)

type Def struct {
	Path      string
	Line, Col int
	Kind      string
	Snippet   string // the definition's source line
}

type LineHit struct {
	N    int
	Text string
}

// FileHits is one file's matching lines (references or search hits).
type FileHits struct {
	Path  string
	Lines []LineHit
}

const (
	qTimeout = 5 * time.Second
	RefsPage = 30 // reference occurrences per page
	maxDefs  = 200
)

// Definitions lists defs of name at commit, ranked same file > same dir > same language > rest.
// fromLine only orders defs inside the same file (nearest first).
func (s *Store) Definitions(ctx context.Context, repoID int64, commit, name, fromPath string, fromLine int) ([]Def, error) {
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	rows, err := s.DB.Query(ctx, `SELECT cf.path, s.line, s.col, s.kind, COALESCE(left(split_part(f.content, E'\n', s.line), 300), '') FROM blob_symbols s
		JOIN commit_files cf ON cf.repo_id=s.repo_id AND cf.blob_sha=s.blob_sha AND cf.commit_sha=$2
		LEFT JOIN file_content_search f ON f.repo_id=s.repo_id AND f.blob_sha=s.blob_sha
		WHERE s.repo_id=$1 AND s.name=$3 AND s.is_def LIMIT 1000`, repoID, commit, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Def
	for rows.Next() {
		var d Def
		if err := rows.Scan(&d.Path, &d.Line, &d.Col, &d.Kind, &d.Snippet); err != nil {
			return nil, err
		}
		d.Snippet = strings.TrimSpace(d.Snippet)
		out = append(out, d)
	}
	rank := func(d Def) int {
		switch {
		case fromPath == "":
			return 3
		case d.Path == fromPath:
			return 0
		case path.Dir(d.Path) == path.Dir(fromPath):
			return 1
		case Detect(d.Path) == Detect(fromPath):
			return 2
		}
		return 3
	}
	abs := func(x int) int {
		if x < 0 {
			return -x
		}
		return x
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Path == fromPath && fromLine > 0 && abs(a.Line-fromLine) != abs(b.Line-fromLine) {
			return abs(a.Line-fromLine) < abs(b.Line-fromLine)
		}
		return a.Line < b.Line
	})
	if len(out) > maxDefs {
		out = out[:maxDefs]
	}
	return out, rows.Err()
}

// References lists non-definition uses of name, grouped by file, RefsPage occurrences per page (1-based).
func (s *Store) References(ctx context.Context, repoID int64, commit, name string, page int) (groups []FileHits, more bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	rows, err := s.DB.Query(ctx, `SELECT cf.path, s.line, COALESCE(left(split_part(f.content, E'\n', s.line), 300), '')
		FROM blob_symbols s
		JOIN commit_files cf ON cf.repo_id=s.repo_id AND cf.blob_sha=s.blob_sha AND cf.commit_sha=$2
		LEFT JOIN file_content_search f ON f.repo_id=s.repo_id AND f.blob_sha=s.blob_sha
		WHERE s.repo_id=$1 AND s.name=$3 AND NOT s.is_def
		ORDER BY cf.path, s.line LIMIT $4 OFFSET $5`, repoID, commit, name, RefsPage+1, max(page-1, 0)*RefsPage)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var p, text string
		var line int
		if err := rows.Scan(&p, &line, &text); err != nil {
			return nil, false, err
		}
		if n++; n > RefsPage {
			more = true
			break
		}
		if len(groups) == 0 || groups[len(groups)-1].Path != p {
			groups = append(groups, FileHits{Path: p})
		}
		g := &groups[len(groups)-1]
		g.Lines = append(g.Lines, LineHit{line, strings.TrimSpace(text)})
	}
	return groups, more, rows.Err()
}

// KnownSymbols returns the names that occur in file path at commit and have a definition
// anywhere in the repo index: these become clickable in the blob view.
func (s *Store) KnownSymbols(ctx context.Context, repoID int64, commit, file string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	rows, err := s.DB.Query(ctx, `SELECT n.name FROM (SELECT DISTINCT s.name FROM commit_files cf
			JOIN blob_symbols s ON s.repo_id=cf.repo_id AND s.blob_sha=cf.blob_sha
			WHERE cf.repo_id=$1 AND cf.commit_sha=$2 AND cf.path=$3) n
		WHERE EXISTS (SELECT 1 FROM blob_symbols d JOIN commit_files c2 ON c2.repo_id=d.repo_id AND c2.blob_sha=d.blob_sha AND c2.commit_sha=$2
			WHERE d.repo_id=$1 AND d.name=n.name AND d.is_def)`, repoID, commit, file)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

const SearchPage = 20 // files per page

func likeEscape(q string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
}

const (
	searchHead = `WITH hit AS (SELECT cf.path, f.content FROM file_content_search f
		JOIN commit_files cf ON cf.repo_id=f.repo_id AND cf.blob_sha=f.blob_sha AND cf.commit_sha=$2
		WHERE f.repo_id=$1 AND `
	searchTail = ` ORDER BY cf.path LIMIT $4 OFFSET $5)
	SELECT h.path, l.n, left(l.t, 300) FROM hit h CROSS JOIN LATERAL
		(SELECT x.t, x.n FROM regexp_split_to_table(h.content, E'\n') WITH ORDINALITY AS x(t, n) WHERE x.t ILIKE $3 LIMIT 3) l
	ORDER BY h.path, l.n`
	// a single token is a trigram substring match (>= 3 chars); several words use full-text AND ($6),
	// with lines shown for the first word
	sqlSubstring = searchHead + `f.content ILIKE $3` + searchTail
	sqlWords     = searchHead + `f.tsv @@ plainto_tsquery('simple', $6)` + searchTail
)

// Search finds files of commit containing q (case-insensitive), SearchPage files per page (1-based).
// Returns ok=false when q is too short to search.
func (s *Store) Search(ctx context.Context, repoID int64, commit, q string, page int) (hits []FileHits, more, ok bool, err error) {
	q = strings.TrimSpace(q)
	words := strings.Fields(q)
	if len(words) == 0 || len(words[0]) < 3 {
		return nil, false, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	sqlq, pat, args := sqlSubstring, "%"+likeEscape(q)+"%", []any(nil)
	if len(words) > 1 {
		sqlq, pat, args = sqlWords, "%"+likeEscape(words[0])+"%", []any{q}
	}
	rows, err := s.DB.Query(ctx, sqlq, append([]any{repoID, commit, pat, SearchPage + 1, max(page-1, 0) * SearchPage}, args...)...)
	if err != nil {
		return nil, false, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, text string
		var n int
		if err := rows.Scan(&p, &n, &text); err != nil {
			return nil, false, true, err
		}
		if len(hits) == 0 || hits[len(hits)-1].Path != p {
			if len(hits) == SearchPage {
				return hits, true, true, nil
			}
			hits = append(hits, FileHits{Path: p})
		}
		g := &hits[len(hits)-1]
		g.Lines = append(g.Lines, LineHit{n, strings.TrimSpace(text)})
	}
	return hits, false, true, rows.Err()
}

type SymbolHit struct {
	Name, Kind, Path string
	Line             int
}

// SymbolSearch lists definitions whose name contains q (trigram index), at most 20.
func (s *Store) SymbolSearch(ctx context.Context, repoID int64, commit, q string) ([]SymbolHit, error) {
	if len(strings.TrimSpace(q)) < 3 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	rows, err := s.DB.Query(ctx, `SELECT s.name, s.kind, cf.path, s.line FROM blob_symbols s
		JOIN commit_files cf ON cf.repo_id=s.repo_id AND cf.blob_sha=s.blob_sha AND cf.commit_sha=$2
		WHERE s.repo_id=$1 AND s.is_def AND s.name ILIKE $3 ORDER BY length(s.name), s.name, cf.path LIMIT 20`,
		repoID, commit, "%"+likeEscape(strings.TrimSpace(q))+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SymbolHit
	for rows.Next() {
		var h SymbolHit
		if err := rows.Scan(&h.Name, &h.Kind, &h.Path, &h.Line); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
