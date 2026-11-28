package registry

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"gitpit/internal/repo"
)

const MediaOCIConfig, MediaOCILayerGzip = "application/vnd.oci.image.config.v1+json", "application/vnd.oci.image.layer.v1.tar+gzip"

// ImportImage publishes a `docker save` or OCI-layout tar as img:tag of rp. open must return a fresh
// reader of the tar each call (entries are looked up with one sequential pass each, so no temp copy
// is needed). Single-platform only: an index inside the tar is rejected.
func (s *Server) ImportImage(ctx context.Context, rp *repo.Repo, open func() (io.ReadCloser, error), img, tag string) (string, error) {
	if raw, err := readTarEntry(open, "manifest.json"); err == nil {
		return s.importDockerSave(ctx, rp, open, raw, img, tag)
	}
	raw, err := readTarEntry(open, "index.json")
	if err != nil {
		return "", errors.New("not a docker save or OCI layout tar (no manifest.json / index.json)")
	}
	return s.importOCI(ctx, rp, open, raw, img, tag)
}

func scanTar(open func() (io.ReadCloser, error), name string, fn func(r io.Reader, size int64) error) error {
	name = path.Clean(name)
	for depth := 0; depth < 4; depth++ { // symlinked layer.tar entries (old docker save)
		rc, err := open()
		if err != nil {
			return err
		}
		tr, link := tar.NewReader(rc), ""
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if path.Clean(strings.TrimPrefix(h.Name, "./")) != name {
				continue
			}
			switch h.Typeflag {
			case tar.TypeSymlink:
				link = path.Join(path.Dir(name), h.Linkname)
			case tar.TypeLink:
				link = path.Clean(h.Linkname)
			default:
				err := fn(tr, h.Size)
				rc.Close()
				return err
			}
			break
		}
		rc.Close()
		if link == "" {
			break
		}
		name = link
	}
	return fmt.Errorf("%s not found in tar", name)
}

func readTarEntry(open func() (io.ReadCloser, error), name string) ([]byte, error) {
	var out []byte
	err := scanTar(open, name, func(r io.Reader, size int64) (err error) {
		if size > 16<<20 {
			return fmt.Errorf("%s is larger than 16 MiB", name)
		}
		out, err = io.ReadAll(r)
		return err
	})
	return out, err
}

// storeEntry stores one tar entry as a blob; want (if set) is the digest it must have.
func (s *Server) storeEntry(ctx context.Context, rp *repo.Repo, open func() (io.ReadCloser, error), name, want string) (descriptor, error) {
	var d descriptor
	err := scanTar(open, name, func(r io.Reader, _ int64) (err error) {
		d.Digest, d.Size, err = s.storeStream(ctx, rp.ID, r)
		return err
	})
	if err == nil && want != "" && d.Digest != want {
		err = fmt.Errorf("%s: content digest %s does not match %s", name, d.Digest, want)
	}
	return d, err
}

func (s *Server) importOCI(ctx context.Context, rp *repo.Repo, open func() (io.ReadCloser, error), index []byte, img, tag string) (string, error) {
	var idx manifestDoc
	if err := json.Unmarshal(index, &idx); err != nil || len(idx.Manifests) == 0 {
		return "", errors.New("index.json lists no manifest")
	}
	top := idx.Manifests[0]
	if !digestRe.MatchString(top.Digest) {
		return "", errors.New("index.json: bad manifest digest")
	}
	blobName := func(d string) string { return "blobs/sha256/" + strings.TrimPrefix(d, "sha256:") }
	body, err := readTarEntry(open, blobName(top.Digest))
	if err != nil {
		return "", err
	}
	var m manifestDoc
	if err := json.Unmarshal(body, &m); err != nil || m.Config == nil || isIndex(top.MediaType) {
		return "", errors.New("multi-platform images are not supported: save a single-platform image")
	}
	for _, d := range blobRefs(body) {
		if !digestRe.MatchString(d) {
			return "", errors.New("manifest has an invalid digest")
		}
		if _, err := s.storeEntry(ctx, rp, open, blobName(d), d); err != nil {
			return "", err
		}
	}
	mt := m.MediaType
	if mt == "" {
		mt = top.MediaType
	}
	digest, e := s.PutManifest(ctx, rp, img, tag, mt, body)
	if e != nil {
		return "", errors.New(e.msg)
	}
	return digest, nil
}

func (s *Server) importDockerSave(ctx context.Context, rp *repo.Repo, open func() (io.ReadCloser, error), raw []byte, img, tag string) (string, error) {
	var list []struct {
		Config string
		Layers []string
	}
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		return "", errors.New("manifest.json is not a docker save manifest")
	}
	if len(list) > 1 {
		return "", errors.New("the tar holds several images: save exactly one")
	}
	cfgBytes, err := readTarEntry(open, list[0].Config)
	if err != nil {
		return "", err
	}
	var cfg struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return "", errors.New("image config is not JSON")
	}
	if len(cfg.RootFS.DiffIDs) != len(list[0].Layers) {
		return "", errors.New("config diff_ids do not match the layer list")
	}
	cd, _, err := s.storeStreamDesc(ctx, rp, bytes.NewReader(cfgBytes), MediaOCIConfig)
	if err != nil {
		return "", err
	}
	out := manifestDoc{SchemaVersion: 2, MediaType: MediaOCIManifest, Config: &cd}
	for i, l := range list[0].Layers {
		var ld descriptor
		err := scanTar(open, l, func(r io.Reader, _ int64) error {
			br := bufio.NewReader(r)
			magic, _ := br.Peek(2)
			if bytes.Equal(magic, []byte{0x1f, 0x8b}) { // already gzip (containerd-style save): keep bytes and digest
				d, _, err := s.storeStreamDesc(ctx, rp, br, MediaOCILayerGzip)
				ld = d
				return err
			}
			// Uncompressed layer: gzip while hashing, verify the diff_id against the config.
			diff := sha256.New()
			pr, pw := io.Pipe()
			go func() {
				zw := gzip.NewWriter(pw)
				_, err := io.Copy(zw, io.TeeReader(br, diff))
				if cerr := zw.Close(); err == nil {
					err = cerr
				}
				pw.CloseWithError(err)
			}()
			d, _, err := s.storeStreamDesc(ctx, rp, pr, MediaOCILayerGzip)
			pr.CloseWithError(err)
			if err == nil && "sha256:"+hex.EncodeToString(diff.Sum(nil)) != cfg.RootFS.DiffIDs[i] {
				err = fmt.Errorf("layer %s does not match diff_id %s", l, cfg.RootFS.DiffIDs[i])
			}
			ld = d
			return err
		})
		if err != nil {
			return "", err
		}
		out.Layers = append(out.Layers, ld)
	}
	body, _ := json.Marshal(out)
	digest, e := s.PutManifest(ctx, rp, img, tag, MediaOCIManifest, body)
	if e != nil {
		return "", errors.New(e.msg)
	}
	return digest, nil
}

func (s *Server) storeStreamDesc(ctx context.Context, rp *repo.Repo, r io.Reader, mt string) (descriptor, int64, error) {
	dg, size, err := s.storeStream(ctx, rp.ID, r)
	return descriptor{MediaType: mt, Digest: dg, Size: size}, size, err
}
