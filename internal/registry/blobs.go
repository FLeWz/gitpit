package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/settings"
)

var errQuota = errors.New("repository registry quota exceeded")

func (s *Server) blobPath(digest string) string {
	h := strings.TrimPrefix(digest, "sha256:")
	return s.dir("blobs", "sha256", h[:2], h)
}

func (s *Server) uploadPath(id string) string { return s.dir("uploads", id) }

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// linkedBlob returns the size of digest if repoID has it linked (the only way a blob is readable).
func (s *Server) linkedBlob(ctx context.Context, repoID int64, digest string) (int64, bool, error) {
	var size int64
	err := s.Repos.DB.QueryRow(ctx, `SELECT b.size FROM registry_repo_blobs l JOIN registry_blobs b ON b.digest=l.digest
		WHERE l.repo_id=$1 AND l.digest=$2`, repoID, digest).Scan(&size)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return size, err == nil, err
}

// checkQuota fails when storing `extra` more bytes would exceed registry_quota_mb for the repo.
func (s *Server) checkQuota(ctx context.Context, repoID, extra int64) error {
	set, err := settings.Get(ctx, s.Repos.DB)
	if err != nil || set.RegistryQuotaMB == 0 {
		return err
	}
	var used int64
	if err := s.Repos.DB.QueryRow(ctx, `SELECT COALESCE(sum(b.size),0) FROM registry_repo_blobs l JOIN registry_blobs b ON b.digest=l.digest
		WHERE l.repo_id=$1`, repoID).Scan(&used); err != nil {
		return err
	}
	if used+extra > int64(set.RegistryQuotaMB)<<20 {
		return errQuota
	}
	return nil
}

// commit moves a fully written file whose sha256 was already verified into the blob store and links
// it to repoID. The file is consumed (moved or removed).
// shortcut: a GC run that deletes this exact old, unlinked blob between rename and insert loses the file; ~ms window.
func (s *Server) commit(ctx context.Context, repoID int64, tmp, digest string, size int64) error {
	defer os.Remove(tmp)
	var have bool
	if err := s.Repos.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM registry_repo_blobs WHERE repo_id=$1 AND digest=$2)`, repoID, digest).Scan(&have); err != nil {
		return err
	}
	if !have {
		if err := s.checkQuota(ctx, repoID, size); err != nil {
			return err
		}
	}
	dst := s.blobPath(digest)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	tx, err := s.Repos.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO registry_blobs (digest, size) VALUES ($1,$2) ON CONFLICT DO NOTHING`, digest, size); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO registry_repo_blobs (repo_id, digest) VALUES ($1,$2) ON CONFLICT (repo_id, digest) DO UPDATE SET created_at=now()`, repoID, digest); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// storeStream hashes r while writing it to an upload-area temp file, then commits it.
func (s *Server) storeStream(ctx context.Context, repoID int64, r io.Reader) (digest string, size int64, err error) {
	if err := os.MkdirAll(s.dir("uploads"), 0o755); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(s.dir("uploads"), "import-*")
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(r, maxBlob+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && size > maxBlob {
		err = fmt.Errorf("blob larger than %d bytes", int64(maxBlob))
	}
	if err != nil {
		os.Remove(f.Name())
		return "", 0, err
	}
	digest = "sha256:" + hex.EncodeToString(h.Sum(nil))
	return digest, size, s.commit(ctx, repoID, f.Name(), digest, size)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// ---- blobs ----

func (s *Server) blob(w http.ResponseWriter, r *http.Request, a *actor, name, digest string) {
	del := r.Method == http.MethodDelete
	if !del && r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		return
	}
	rp, _, ok := s.lookup(w, r, a, name, del)
	if !ok {
		return
	}
	if !digestRe.MatchString(digest) {
		writeErr(w, http.StatusBadRequest, "DIGEST_INVALID", "only sha256:<64 hex> digests are supported")
		return
	}
	size, found, err := s.linkedBlob(r.Context(), rp.ID, digest)
	if err != nil {
		internal(w, "blob lookup", err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
		return
	}
	if del {
		// Only the repo link goes; the bytes stay until GC finds no repo uses them.
		if _, err := s.Repos.DB.Exec(r.Context(), `DELETE FROM registry_repo_blobs WHERE repo_id=$1 AND digest=$2`, rp.ID, digest); err != nil {
			internal(w, "blob delete", err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	f, err := os.Open(s.blobPath(digest))
	if err != nil {
		writeErr(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Docker-Content-Digest", digest)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("ETag", `"`+digest+`"`)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(f, 0, size)) // Range, HEAD, Content-Length
}

// ---- uploads ----

var contentRangeRe = regexp.MustCompile(`^(?:bytes )?(\d+)-(\d+)$`)

func (s *Server) uploads(w http.ResponseWriter, r *http.Request, a *actor, name, id string) {
	rp, _, ok := s.lookup(w, r, a, name, true)
	if !ok {
		return
	}
	ctx := r.Context()
	if id == "" {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
			return
		}
		s.startUpload(w, r, a, name, rp.ID)
		return
	}
	path := s.uploadPath(id)
	var owner int64
	err := s.Repos.DB.QueryRow(ctx, `SELECT repo_id FROM registry_uploads WHERE uuid=$1`, id).Scan(&owner)
	if !uuidRe.MatchString(id) || errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != rp.ID) {
		writeErr(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown to registry")
		return
	}
	if err != nil {
		internal(w, "upload lookup", err)
		return
	}
	loc := "/v2/" + name + "/blobs/uploads/" + id
	progress := func(code int) {
		fi, err := os.Stat(path)
		if err != nil {
			internal(w, "upload stat", err)
			return
		}
		h := w.Header()
		h.Set("Location", loc)
		h.Set("Docker-Upload-UUID", id)
		h.Set("Range", "0-"+strconv.FormatInt(max(fi.Size()-1, 0), 10))
		w.WriteHeader(code)
	}
	drop := func() {
		os.Remove(path)
		s.Repos.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM registry_uploads WHERE uuid=$1`, id)
	}
	switch r.Method {
	case http.MethodGet:
		progress(http.StatusNoContent)
	case http.MethodDelete:
		drop()
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		if st, bad := s.appendChunk(w, r, rp.ID, path); !bad {
			progress(http.StatusAccepted)
		} else if st == 0 { // quota / size problem: the upload cannot continue
			drop()
		}
	case http.MethodPut:
		s.finishUpload(w, r, rp.ID, name, path, drop)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
	}
}

// appendChunk appends the request body to the upload file. bad=true: a response was written
// (st==0 means the upload must be dropped).
func (s *Server) appendChunk(w http.ResponseWriter, r *http.Request, repoID int64, path string) (st int, bad bool) {
	fi, err := os.Stat(path)
	if err != nil {
		internal(w, "upload stat", err)
		return 1, true
	}
	if m := contentRangeRe.FindStringSubmatch(r.Header.Get("Content-Range")); m != nil {
		if start, _ := strconv.ParseInt(m[1], 10, 64); start != fi.Size() {
			w.Header().Set("Range", "0-"+strconv.FormatInt(max(fi.Size()-1, 0), 10))
			writeErr(w, http.StatusRequestedRangeNotSatisfiable, "BLOB_UPLOAD_INVALID", "Content-Range does not continue the upload")
			return 1, true
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		internal(w, "upload open", err)
		return 1, true
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, maxBlob-fi.Size()+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		internal(w, "upload write", err)
		return 1, true
	}
	if fi.Size()+n > maxBlob {
		writeErr(w, http.StatusRequestEntityTooLarge, "SIZE_INVALID", "blob larger than the registry limit")
		return 0, true
	}
	if err := s.checkQuota(r.Context(), repoID, fi.Size()+n); err != nil {
		if errors.Is(err, errQuota) {
			writeErr(w, http.StatusForbidden, "DENIED", err.Error())
			return 0, true
		}
		internal(w, "quota", err)
		return 1, true
	}
	return 1, false
}

func (s *Server) finishUpload(w http.ResponseWriter, r *http.Request, repoID int64, name, path string, drop func()) {
	digest := r.URL.Query().Get("digest")
	if !digestRe.MatchString(digest) {
		writeErr(w, http.StatusBadRequest, "DIGEST_INVALID", "digest query parameter must be sha256:<64 hex>")
		return
	}
	if r.ContentLength != 0 {
		if st, bad := s.appendChunk(w, r, repoID, path); bad {
			if st == 0 {
				drop()
			}
			return
		}
	}
	s.verifyAndCommit(w, r, repoID, name, path, digest, drop)
}

// verifyAndCommit hashes the finished upload file (streamed from disk), compares, and links the blob.
func (s *Server) verifyAndCommit(w http.ResponseWriter, r *http.Request, repoID int64, name, path, digest string, drop func()) {
	got, err := hashFile(path)
	if err != nil {
		internal(w, "upload hash", err)
		return
	}
	if got != digest {
		drop()
		writeErr(w, http.StatusBadRequest, "DIGEST_INVALID", "digest does not match the uploaded content")
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		internal(w, "upload stat", err)
		return
	}
	switch err := s.commit(r.Context(), repoID, path, digest, fi.Size()); {
	case errors.Is(err, errQuota):
		drop()
		writeErr(w, http.StatusForbidden, "DENIED", err.Error())
		return
	case err != nil:
		internal(w, "blob commit", err)
		return
	}
	s.Repos.DB.Exec(context.WithoutCancel(r.Context()), `DELETE FROM registry_uploads WHERE uuid=$1`, filepath.Base(path))
	h := w.Header()
	h.Set("Location", "/v2/"+name+"/blobs/"+digest)
	h.Set("Docker-Content-Digest", digest)
	w.WriteHeader(http.StatusCreated)
}

// startUpload handles POST /blobs/uploads/: cross-repo mount, monolithic (?digest=) or a new session.
func (s *Server) startUpload(w http.ResponseWriter, r *http.Request, a *actor, name string, repoID int64) {
	ctx, q := r.Context(), r.URL.Query()
	if d, from := q.Get("mount"), q.Get("from"); d != "" && from != "" && digestRe.MatchString(d) {
		// Mounting needs read access to the source repo AND the blob linked there; otherwise fall through to a normal upload.
		if src, _, e := s.find(ctx, a, from, false); e == nil {
			if size, found, err := s.linkedBlob(ctx, src.ID, d); err == nil && found {
				if err := s.checkQuota(ctx, repoID, size); err != nil {
					if errors.Is(err, errQuota) {
						writeErr(w, http.StatusForbidden, "DENIED", err.Error())
					} else {
						internal(w, "quota", err)
					}
					return
				}
				if _, err := s.Repos.DB.Exec(ctx, `INSERT INTO registry_repo_blobs (repo_id, digest) VALUES ($1,$2) ON CONFLICT (repo_id, digest) DO UPDATE SET created_at=now()`, repoID, d); err != nil {
					internal(w, "mount", err)
					return
				}
				w.Header().Set("Location", "/v2/"+name+"/blobs/"+d)
				w.Header().Set("Docker-Content-Digest", d)
				w.WriteHeader(http.StatusCreated)
				return
			}
		}
	}
	id := newUUID()
	if err := os.MkdirAll(s.dir("uploads"), 0o755); err != nil {
		internal(w, "mkdir", err)
		return
	}
	f, err := os.OpenFile(s.uploadPath(id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		err = f.Close()
	}
	if err == nil {
		_, err = s.Repos.DB.Exec(ctx, `INSERT INTO registry_uploads (uuid, repo_id) VALUES ($1,$2)`, id, repoID)
	}
	if err != nil {
		internal(w, "upload create", err)
		return
	}
	drop := func() {
		os.Remove(s.uploadPath(id))
		s.Repos.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM registry_uploads WHERE uuid=$1`, id)
	}
	if digest := q.Get("digest"); digest != "" { // monolithic upload
		if !digestRe.MatchString(digest) {
			drop()
			writeErr(w, http.StatusBadRequest, "DIGEST_INVALID", "digest must be sha256:<64 hex>")
			return
		}
		if st, bad := s.appendChunk(w, r, repoID, s.uploadPath(id)); bad {
			if st == 0 {
				drop()
			}
			return
		}
		s.verifyAndCommit(w, r, repoID, name, s.uploadPath(id), digest, drop)
		return
	}
	h := w.Header()
	h.Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
	h.Set("Docker-Upload-UUID", id)
	h.Set("Range", "0-0")
	w.WriteHeader(http.StatusAccepted)
}
