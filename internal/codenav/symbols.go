package codenav

import (
	"context"
	"strings"
)

// DisplayName is the human name of a language ("cpp" -> "C++").
func DisplayName(l Language) string {
	switch l {
	case "":
		return ""
	case "cpp":
		return "C++"
	case "csharp":
		return "C#"
	case "php":
		return "PHP"
	case "javascript":
		return "JavaScript"
	case "typescript":
		return "TypeScript"
	}
	return strings.ToUpper(string(l[:1])) + string(l[1:])
}

// extPatterns turns a language into LIKE patterns over lower(path); nil for unknown languages.
func extPatterns(l Language) []string {
	d, ok := registry[l]
	if !ok {
		return []string{}
	}
	out := make([]string, len(d.exts))
	for i, e := range d.exts {
		out[i] = "%" + e
	}
	return out
}

// ReferenceCount is the number of non-definition uses of name at commit.
func (s *Store) ReferenceCount(ctx context.Context, repoID int64, commit, name string) (n int, err error) {
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	err = s.DB.QueryRow(ctx, `SELECT count(*) FROM blob_symbols s
		JOIN commit_files cf ON cf.repo_id=s.repo_id AND cf.blob_sha=s.blob_sha AND cf.commit_sha=$2
		WHERE s.repo_id=$1 AND s.name=$3 AND NOT s.is_def`, repoID, commit, name).Scan(&n)
	return
}

// CodeCount is the number of files Search would match (same rules: one token = substring, words = AND).
func (s *Store) CodeCount(ctx context.Context, repoID int64, commit, q string) (n int, err error) {
	q = strings.TrimSpace(q)
	words := strings.Fields(q)
	if len(words) == 0 || len(words[0]) < 3 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	cond, arg := `f.content ILIKE $3`, any("%"+likeEscape(q)+"%")
	if len(words) > 1 {
		cond, arg = `f.tsv @@ plainto_tsquery('simple', $3)`, q
	}
	err = s.DB.QueryRow(ctx, `SELECT count(*) FROM file_content_search f
		JOIN commit_files cf ON cf.repo_id=f.repo_id AND cf.blob_sha=f.blob_sha AND cf.commit_sha=$2
		WHERE f.repo_id=$1 AND `+cond, repoID, commit, arg).Scan(&n)
	return
}

const SymbolsPage = 30

// SymbolPage is one page of symbol-search results plus facet counts (kinds ignore the kind filter,
// languages ignore the language filter, so the sidebar shows what a click would yield).
type SymbolPage struct {
	Hits  []SymbolHit
	More  bool
	Total int
	Kinds map[string]int
	Langs map[Language]int
}

// SymbolSearchPage finds definitions whose name contains q (trigram, case-insensitive), exact name
// first, then prefix, then shorter names. kind and lang ("" = any) filter the page; q needs >= 3 chars.
func (s *Store) SymbolSearchPage(ctx context.Context, repoID int64, commit, q, kind string, lang Language, page int) (SymbolPage, error) {
	out := SymbolPage{Kinds: map[string]int{}, Langs: map[Language]int{}}
	q = strings.TrimSpace(q)
	if len(q) < 3 {
		return out, nil
	}
	if len(extPatterns(lang)) == 0 { // unknown language: no filter
		lang = ""
	}
	ctx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	const from = ` FROM blob_symbols s JOIN commit_files cf ON cf.repo_id=s.repo_id AND cf.blob_sha=s.blob_sha AND cf.commit_sha=$2
		WHERE s.repo_id=$1 AND s.is_def AND s.name ILIKE $3`
	pat := "%" + likeEscape(q) + "%"
	rows, err := s.DB.Query(ctx, `SELECT s.kind, COALESCE(substring(lower(cf.path) from '\.[^./]*$'), ''), count(*)`+from+` GROUP BY 1, 2`, repoID, commit, pat)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var k, ext string
		var n int
		if err := rows.Scan(&k, &ext, &n); err != nil {
			rows.Close()
			return out, err
		}
		l := Detect("x" + ext)
		if lang == "" || l == lang {
			out.Kinds[k] += n
		}
		if kind == "" || k == kind {
			out.Langs[l] += n
			if lang == "" || l == lang {
				out.Total += n
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	exts := []string{}
	if lang != "" {
		exts = extPatterns(lang)
	}
	rows, err = s.DB.Query(ctx, `SELECT s.name, s.kind, cf.path, s.line`+from+`
		AND ($4 = '' OR s.kind = $4) AND (cardinality($5::text[]) = 0 OR lower(cf.path) LIKE ANY($5))
		ORDER BY (lower(s.name) = lower($6)) DESC, (s.name ILIKE $7) DESC, length(s.name), s.name, cf.path, s.line
		LIMIT $8 OFFSET $9`, repoID, commit, pat, kind, exts, q, likeEscape(q)+"%", SymbolsPage+1, max(page-1, 0)*SymbolsPage)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var h SymbolHit
		if err := rows.Scan(&h.Name, &h.Kind, &h.Path, &h.Line); err != nil {
			return out, err
		}
		if len(out.Hits) == SymbolsPage {
			out.More = true
			break
		}
		out.Hits = append(out.Hits, h)
	}
	return out, rows.Err()
}
