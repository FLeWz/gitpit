package registry

import (
	"context"
	"log/slog"
	"os"
	"time"
)

const (
	staleUpload = 24 * time.Hour
	blobGrace   = time.Hour // a fresh blob may be waiting for its manifest
)

// Run does the daily cleanup until ctx ends.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		s.GC(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// GC drops stale upload sessions, repo links of blobs no manifest of that repo uses (older than the
// grace period), and blob files no repo links any more.
func (s *Server) GC(ctx context.Context) {
	db := s.Repos.DB
	now := time.Now()
	// uploads: rows first, then files (also catches files whose row is gone)
	if _, err := db.Exec(ctx, `DELETE FROM registry_uploads WHERE started_at < $1`, now.Add(-staleUpload)); err != nil {
		slog.Error("registry gc uploads", "err", err)
	}
	live := map[string]bool{}
	if rows, err := db.Query(ctx, `SELECT uuid FROM registry_uploads`); err == nil {
		for rows.Next() {
			var id string
			rows.Scan(&id)
			live[id] = true
		}
		rows.Close()
	}
	ents, _ := os.ReadDir(s.dir("uploads"))
	for _, e := range ents {
		if i, err := e.Info(); err == nil && !live[e.Name()] && now.Sub(i.ModTime()) > staleUpload {
			os.Remove(s.dir("uploads", e.Name()))
		}
	}
	// repo links not referenced by any manifest of the repo
	used := map[int64]map[string]bool{}
	rows, err := db.Query(ctx, `SELECT repo_id, body FROM registry_manifests WHERE media_type IN ($1,$2)`, MediaDockerManifest, MediaOCIManifest)
	if err != nil {
		slog.Error("registry gc manifests", "err", err)
		return
	}
	for rows.Next() {
		var id int64
		var body []byte
		if rows.Scan(&id, &body) != nil {
			continue
		}
		if used[id] == nil {
			used[id] = map[string]bool{}
		}
		for _, d := range blobRefs(body) {
			used[id][d] = true
		}
	}
	rows.Close()
	type link struct {
		id int64
		d  string
	}
	var drop []link
	rows, err = db.Query(ctx, `SELECT repo_id, digest FROM registry_repo_blobs WHERE created_at < $1`, now.Add(-blobGrace))
	if err != nil {
		slog.Error("registry gc links", "err", err)
		return
	}
	for rows.Next() {
		var l link
		if rows.Scan(&l.id, &l.d) == nil && !used[l.id][l.d] {
			drop = append(drop, l)
		}
	}
	rows.Close()
	for _, l := range drop {
		db.Exec(ctx, `DELETE FROM registry_repo_blobs WHERE repo_id=$1 AND digest=$2 AND created_at < $3`, l.id, l.d, now.Add(-blobGrace))
	}
	// blobs nobody links
	rows, err = db.Query(ctx, `DELETE FROM registry_blobs b WHERE b.created_at < $1
		AND NOT EXISTS (SELECT 1 FROM registry_repo_blobs l WHERE l.digest=b.digest) RETURNING b.digest`, now.Add(-blobGrace))
	if err != nil {
		slog.Error("registry gc blobs", "err", err)
		return
	}
	var gone []string
	for rows.Next() {
		var d string
		if rows.Scan(&d) == nil {
			gone = append(gone, d)
		}
	}
	rows.Close()
	for _, d := range gone {
		os.Remove(s.blobPath(d))
	}
}
