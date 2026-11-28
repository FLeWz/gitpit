package registry

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// Tag is one tag row of the packages UI.
type Tag struct {
	Image, Tag, Digest, MediaType string
	Size                          int64 // config + layers of an image manifest (0 for an index)
	Platform                      string
	Updated                       time.Time
}

// Image groups the tags of one image path ("" = the repo's default image).
type Image struct {
	Path    string
	Tags    []Tag
	Updated time.Time
}

// Tags lists tags of a repo (all images, or only img when onlyImg is set), newest first.
func (s *Server) Tags(ctx context.Context, repoID int64, img string, onlyImg bool) ([]Tag, error) {
	rows, err := s.Repos.DB.Query(ctx, `SELECT t.image_path, t.tag, m.digest, m.media_type, m.body, t.updated_at
		FROM registry_tags t JOIN registry_manifests m ON m.id=t.manifest_id
		WHERE t.repo_id=$1 AND (NOT $3 OR t.image_path=$2) ORDER BY t.image_path, t.updated_at DESC, t.tag`, repoID, img, onlyImg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tag
	for rows.Next() {
		var t Tag
		var body []byte
		if err := rows.Scan(&t.Image, &t.Tag, &t.Digest, &t.MediaType, &body, &t.Updated); err != nil {
			return nil, err
		}
		t.Size, t.Platform = s.describe(t.MediaType, body)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Images groups Tags by image path.
func (s *Server) Images(ctx context.Context, repoID int64) ([]Image, error) {
	tags, err := s.Tags(ctx, repoID, "", false)
	if err != nil {
		return nil, err
	}
	var out []Image
	for _, t := range tags {
		if n := len(out); n == 0 || out[n-1].Path != t.Image {
			out = append(out, Image{Path: t.Image, Updated: t.Updated})
		}
		i := &out[len(out)-1]
		i.Tags = append(i.Tags, t)
	}
	return out, nil
}

// describe returns the size of an image manifest and its platform (from the config blob, or the
// index entries); cheap and best effort.
func (s *Server) describe(mt string, body []byte) (size int64, platform string) {
	var d struct {
		Config    *descriptor `json:"config"`
		Layers    []descriptor
		Manifests []struct {
			Platform struct{ OS, Architecture string } `json:"platform"`
		}
	}
	if json.Unmarshal(body, &d) != nil {
		return 0, ""
	}
	if isIndex(mt) {
		var ps []string
		for _, m := range d.Manifests {
			if m.Platform.OS != "" && m.Platform.OS != "unknown" {
				ps = append(ps, m.Platform.OS+"/"+m.Platform.Architecture)
			}
		}
		return 0, strings.Join(ps, ", ")
	}
	if d.Config == nil || !digestRe.MatchString(d.Config.Digest) {
		return 0, ""
	}
	size = d.Config.Size
	for _, l := range d.Layers {
		size += l.Size
	}
	if raw, err := os.ReadFile(s.blobPath(d.Config.Digest)); err == nil && len(raw) < 4<<20 {
		var c struct{ OS, Architecture string }
		if json.Unmarshal(raw, &c) == nil && c.OS != "" {
			platform = c.OS + "/" + c.Architecture
		}
	}
	return size, platform
}

// DeleteTag removes a tag; the manifest goes with it when nothing else (a tag or an index) can use it.
// Blob bytes are reclaimed later by GC.
func (s *Server) DeleteTag(ctx context.Context, repoID int64, img, tag string) error {
	var mid int64
	if err := s.Repos.DB.QueryRow(ctx, `DELETE FROM registry_tags WHERE repo_id=$1 AND image_path=$2 AND tag=$3 RETURNING manifest_id`, repoID, img, tag).Scan(&mid); err != nil {
		return err
	}
	_, err := s.Repos.DB.Exec(ctx, `DELETE FROM registry_manifests m WHERE m.id=$1
		AND NOT EXISTS (SELECT 1 FROM registry_tags WHERE manifest_id=m.id)
		AND NOT EXISTS (SELECT 1 FROM registry_manifests i WHERE i.repo_id=m.repo_id AND i.image_path=m.image_path AND i.media_type IN ($2,$3))`,
		mid, MediaDockerList, MediaOCIIndex)
	return err
}

// DeleteImage removes every manifest and tag of an image path.
func (s *Server) DeleteImage(ctx context.Context, repoID int64, img string) error {
	_, err := s.Repos.DB.Exec(ctx, `DELETE FROM registry_manifests WHERE repo_id=$1 AND image_path=$2`, repoID, img)
	return err
}

// Usage is the bytes of blobs linked to the repo.
func (s *Server) Usage(ctx context.Context, repoID int64) (n int64, err error) {
	err = s.Repos.DB.QueryRow(ctx, `SELECT COALESCE(sum(b.size),0) FROM registry_repo_blobs l JOIN registry_blobs b ON b.digest=l.digest WHERE l.repo_id=$1`, repoID).Scan(&n)
	return
}

// ImageSummary is one image of the repo sidebar: tag count and the most recently pushed tag.
type ImageSummary struct {
	Path, Tag string
	Tags      int
}

// Summary lists up to limit images (most recently pushed first) and the total image count, in one query
// that never reads manifest bodies.
func (s *Server) Summary(ctx context.Context, repoID int64, limit int) ([]ImageSummary, int, error) {
	rows, err := s.Repos.DB.Query(ctx, `SELECT image_path, count(*), (array_agg(tag ORDER BY updated_at DESC, tag))[1], count(*) OVER ()
		FROM registry_tags WHERE repo_id=$1 GROUP BY image_path ORDER BY max(updated_at) DESC, image_path LIMIT $2`, repoID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ImageSummary
	total := 0
	for rows.Next() {
		var i ImageSummary
		if err := rows.Scan(&i.Path, &i.Tags, &i.Tag, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, i)
	}
	return out, total, rows.Err()
}
