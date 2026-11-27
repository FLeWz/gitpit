package web

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"gitpit/internal/user"
)

var started = time.Now()

// statTables are fixed names (never user input) so they can be inlined in SQL.
var statTables = []string{"users", "repos", "issues", "issue_comments", "pipelines", "jobs", "runners", "sessions"}

type tableCount struct {
	Name string
	Rows int64
}

// rssBytes reads VmRSS from /proc/self/status; 0 when unavailable (non-Linux).
func rssBytes() uint64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			var kb uint64
			for _, c := range strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")) {
				if c < '0' || c > '9' {
					return 0
				}
				kb = kb*10 + uint64(c-'0')
			}
			return kb << 10
		}
	}
	return 0
}

func (s *Server) adminStats(w http.ResponseWriter, r *http.Request, u *user.User) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	d := map[string]any{"Goroutines": runtime.NumGoroutine(), "Heap": ms.HeapAlloc, "Sys": ms.Sys, "RSS": rssBytes(),
		"Uptime": time.Since(started).Truncate(time.Second).String(), "GoVersion": runtime.Version()}
	var size int64
	var pending, online int
	if err := s.Pool.QueryRow(ctx, `SELECT pg_database_size(current_database()),
		(SELECT count(*) FROM jobs WHERE status='pending'),
		(SELECT count(*) FROM runners WHERE last_seen > now() - interval '2 minutes')`).Scan(&size, &pending, &online); err != nil {
		s.Fail(w, r, err)
		return
	}
	d["DBSize"], d["Pending"], d["Online"] = size, pending, online
	var tables []tableCount
	for _, t := range statTables {
		var n int64
		if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM `+t).Scan(&n); err != nil {
			s.Fail(w, r, err)
			return
		}
		tables = append(tables, tableCount{t, n})
	}
	d["Tables"] = tables
	if out, err := exec.CommandContext(ctx, "git", "version").Output(); err == nil {
		d["Git"] = strings.TrimSpace(string(out))
	}
	s.Render(w, r, 200, "admin_stats", Page{Title: "System stats", Data: d})
}
