package git

import (
	"bufio"
	"context"
	"sort"
	"strconv"
	"strings"
)

// Contributor is one author identity (de-duplicated by lowercase email) with its commit count.
type Contributor struct {
	Name, Email string
	Commits     int
}

// Contributors streams `git log` of ref (at most maxCommits, mailmap applied) and aggregates authors in Go:
// de-duplicated by lowercase email, name = the newest one seen, sorted by commits (then name).
func (r Repo) Contributors(ctx context.Context, ref string, maxCommits int) ([]Contributor, error) {
	if err := ValidRef(ref); err != nil {
		return nil, err
	}
	p, err := r.start(ctx, nil, "log", "-n", strconv.Itoa(maxCommits), "--format=%aN%x00%aE", "--end-of-options", ref)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	agg := map[string]*Contributor{}
	sc := bufio.NewScanner(p)
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	for sc.Scan() {
		name, email, _ := strings.Cut(sc.Text(), "\x00")
		addAuthor(agg, name, email)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return sortContributors(agg), nil
}

func addAuthor(agg map[string]*Contributor, name, email string) {
	k := strings.ToLower(email)
	if k == "" {
		k = "name:" + strings.ToLower(name)
	}
	if c := agg[k]; c != nil {
		c.Commits++
	} else {
		agg[k] = &Contributor{Name: name, Email: email, Commits: 1}
	}
}

func sortContributors(agg map[string]*Contributor) []Contributor {
	out := make([]Contributor, 0, len(agg))
	for _, c := range agg {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Commits != out[j].Commits {
			return out[i].Commits > out[j].Commits
		}
		return out[i].Name < out[j].Name
	})
	return out
}
