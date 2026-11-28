package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/repo"
)

const (
	MediaDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	MediaDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	MediaOCIIndex       = "application/vnd.oci.image.index.v1+json"
)

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type manifestDoc struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        *descriptor  `json:"config"`
	Layers        []descriptor `json:"layers"`
	Manifests     []descriptor `json:"manifests"`
}

func isIndex(mt string) bool { return mt == MediaDockerList || mt == MediaOCIIndex }
func isImage(mt string) bool { return mt == MediaDockerManifest || mt == MediaOCIManifest }

// blobRefs lists the config and layer digests an image manifest points to.
func blobRefs(body []byte) []string {
	var d manifestDoc
	if json.Unmarshal(body, &d) != nil || d.Config == nil {
		return nil
	}
	out := []string{d.Config.Digest}
	for _, l := range d.Layers {
		out = append(out, l.Digest)
	}
	return out
}

// PutManifest validates and stores a manifest for repo rp / image img under ref (tag or digest),
// returning its digest. Referenced blobs must be linked to the repo, referenced manifests must exist.
func (s *Server) PutManifest(ctx context.Context, rp *repo.Repo, img, ref, mediaType string, body []byte) (string, *apiErr) {
	bad := func(code, msg string) (string, *apiErr) { return "", &apiErr{http.StatusBadRequest, code, msg} }
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	isDigest := digestRe.MatchString(ref)
	switch {
	case isDigest && ref != digest:
		return bad("DIGEST_INVALID", "manifest digest does not match the reference")
	case !isDigest && !tagRe.MatchString(ref):
		return bad("TAG_INVALID", "invalid tag")
	}
	var d manifestDoc
	if err := json.Unmarshal(body, &d); err != nil || d.SchemaVersion != 2 {
		return bad("MANIFEST_INVALID", "manifest must be JSON with schemaVersion 2")
	}
	if i := strings.Index(mediaType, ";"); i >= 0 {
		mediaType = strings.TrimSpace(mediaType[:i])
	}
	if d.MediaType != "" && d.MediaType != mediaType {
		return bad("MANIFEST_INVALID", "mediaType does not match Content-Type")
	}
	var refs []string
	table := "registry_repo_blobs"
	switch {
	case isImage(mediaType):
		if d.Config == nil {
			return bad("MANIFEST_INVALID", "image manifest without config")
		}
		refs = blobRefs(body)
	case isIndex(mediaType):
		table = "registry_manifests"
		for _, m := range d.Manifests {
			refs = append(refs, m.Digest)
		}
	default:
		return bad("MANIFEST_INVALID", "unsupported manifest media type "+mediaType)
	}
	uniq := map[string]bool{}
	for _, x := range refs {
		if !digestRe.MatchString(x) {
			return bad("MANIFEST_INVALID", "invalid digest in manifest: "+x)
		}
		uniq[x] = true
	}
	var have int
	var err error
	if table == "registry_manifests" {
		err = s.Repos.DB.QueryRow(ctx, `SELECT count(DISTINCT digest) FROM registry_manifests WHERE repo_id=$1 AND image_path=$2 AND digest = ANY($3)`, rp.ID, img, refs).Scan(&have)
	} else {
		err = s.Repos.DB.QueryRow(ctx, `SELECT count(*) FROM registry_repo_blobs WHERE repo_id=$1 AND digest = ANY($2)`, rp.ID, refs).Scan(&have)
	}
	if err != nil {
		return "", s.dbErr("manifest refs", err)
	}
	if have != len(uniq) {
		return bad("MANIFEST_BLOB_UNKNOWN", "manifest references a blob or manifest that is not in this repository")
	}
	tx, err := s.Repos.DB.Begin(ctx)
	if err != nil {
		return "", s.dbErr("begin", err)
	}
	defer tx.Rollback(ctx)
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO registry_manifests (repo_id, image_path, digest, media_type, size, body) VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (repo_id, image_path, digest) DO UPDATE SET media_type=EXCLUDED.media_type RETURNING id`,
		rp.ID, img, digest, mediaType, len(body), body).Scan(&id); err != nil {
		return "", s.dbErr("manifest insert", err)
	}
	if !isDigest {
		if _, err := tx.Exec(ctx, `INSERT INTO registry_tags (repo_id, image_path, tag, manifest_id) VALUES ($1,$2,$3,$4)
			ON CONFLICT (repo_id, image_path, tag) DO UPDATE SET manifest_id=EXCLUDED.manifest_id, updated_at=now()`, rp.ID, img, ref, id); err != nil {
			return "", s.dbErr("tag", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", s.dbErr("commit", err)
	}
	return digest, nil
}

func (s *Server) dbErr(what string, err error) *apiErr {
	slog.Error("registry "+what, "err", err)
	return &apiErr{http.StatusInternalServerError, "UNKNOWN", "internal error"}
}

func (s *Server) manifest(w http.ResponseWriter, r *http.Request, a *actor, name, ref string) {
	m := r.Method
	if m != http.MethodGet && m != http.MethodHead && m != http.MethodPut && m != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		return
	}
	write := m == http.MethodPut || m == http.MethodDelete
	rp, img, ok := s.lookup(w, r, a, name, write)
	if !ok {
		return
	}
	ctx := r.Context()
	isDigest := digestRe.MatchString(ref)
	if !isDigest && !tagRe.MatchString(ref) {
		writeErr(w, http.StatusBadRequest, "TAG_INVALID", "invalid tag or digest")
		return
	}
	if m == http.MethodPut {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxManifest))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "MANIFEST_INVALID", "manifest too large or unreadable")
			return
		}
		digest, e := s.PutManifest(ctx, rp, img, ref, r.Header.Get("Content-Type"), body)
		if e != nil {
			e.write(w)
			return
		}
		h := w.Header()
		h.Set("Location", "/v2/"+name+"/manifests/"+digest)
		h.Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)
		return
	}
	var id int64
	var digest, mt string
	var body []byte
	var err error
	if isDigest {
		err = s.Repos.DB.QueryRow(ctx, `SELECT id, digest, media_type, body FROM registry_manifests WHERE repo_id=$1 AND image_path=$2 AND digest=$3`,
			rp.ID, img, ref).Scan(&id, &digest, &mt, &body)
	} else {
		err = s.Repos.DB.QueryRow(ctx, `SELECT m.id, m.digest, m.media_type, m.body FROM registry_tags t JOIN registry_manifests m ON m.id=t.manifest_id
			WHERE t.repo_id=$1 AND t.image_path=$2 AND t.tag=$3`, rp.ID, img, ref).Scan(&id, &digest, &mt, &body)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
		return
	}
	if err != nil {
		internal(w, "manifest lookup", err)
		return
	}
	if m == http.MethodDelete {
		// By digest: the manifest and every tag on it. By tag: just the tag.
		if isDigest {
			_, err = s.Repos.DB.Exec(ctx, `DELETE FROM registry_manifests WHERE id=$1`, id)
		} else {
			_, err = s.Repos.DB.Exec(ctx, `DELETE FROM registry_tags WHERE repo_id=$1 AND image_path=$2 AND tag=$3`, rp.ID, img, ref)
		}
		if err != nil {
			internal(w, "manifest delete", err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	h := w.Header()
	h.Set("Content-Type", mt)
	h.Set("Docker-Content-Digest", digest)
	h.Set("ETag", `"`+digest+`"`)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if m == http.MethodGet {
		w.Write(body)
	}
}

func (s *Server) tags(w http.ResponseWriter, r *http.Request, a *actor, name string) {
	rp, img, ok := s.lookup(w, r, a, name, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	n := 100000
	if v := q.Get("n"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "PAGINATION_NUMBER_INVALID", "invalid n")
			return
		}
	}
	rows, err := s.Repos.DB.Query(r.Context(), `SELECT tag FROM registry_tags WHERE repo_id=$1 AND image_path=$2 AND tag COLLATE "C" > $3
		ORDER BY tag COLLATE "C" LIMIT $4`, rp.ID, img, q.Get("last"), n+1)
	if err != nil {
		internal(w, "tags", err)
		return
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			internal(w, "tags", err)
			return
		}
		tags = append(tags, t)
	}
	if rows.Err() != nil {
		internal(w, "tags", rows.Err())
		return
	}
	if len(tags) > n {
		tags = tags[:n]
		w.Header().Set("Link", "</v2/"+name+"/tags/list?n="+strconv.Itoa(n)+"&last="+url.QueryEscape(tags[n-1])+`>; rel="next"`)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"name": name, "tags": tags})
}

// catalog lists image names with at least one manifest, restricted to repos the viewer can read.
// shortcut: filtered and paged in memory; fine until an instance has tens of thousands of images.
func (s *Server) catalog(w http.ResponseWriter, r *http.Request, a *actor) {
	if !a.authed {
		challenge(w)
		return
	}
	rows, err := s.Repos.DB.Query(r.Context(), `SELECT DISTINCT repo_id, image_path FROM registry_manifests`)
	if err != nil {
		internal(w, "catalog", err)
		return
	}
	type key struct {
		id  int64
		img string
	}
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.id, &k.img); err != nil {
			rows.Close()
			internal(w, "catalog", err)
			return
		}
		keys = append(keys, k)
	}
	rows.Close()
	readable := map[int64]*repo.Repo{}
	var names []string
	for _, k := range keys {
		rp, seen := readable[k.id]
		if !seen {
			if rp, err = s.Repos.GetByID(r.Context(), a.u, k.id); err != nil || !a.can(rp, false) {
				rp = nil
			}
			readable[k.id] = rp
		}
		if rp != nil {
			n := strings.ToLower(rp.Owner + "/" + rp.Name)
			if k.img != "" {
				n += "/" + k.img
			}
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if last := r.URL.Query().Get("last"); last != "" {
		i, _ := slices.BinarySearch(names, last)
		for i < len(names) && names[i] <= last {
			i++
		}
		names = names[i:]
	}
	if v := r.URL.Query().Get("n"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(names) {
			names = names[:n]
			if n > 0 {
				w.Header().Set("Link", "</v2/_catalog?n="+v+"&last="+url.QueryEscape(names[n-1])+`>; rel="next"`)
			}
		}
	}
	if names == nil {
		names = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"repositories": names})
}
