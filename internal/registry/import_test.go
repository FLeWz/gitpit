package registry_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"gitpit/internal/registry"
)

func mkTar(files map[string][]byte, order ...string) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, n := range order {
		tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg})
		tw.Write(files[n])
	}
	tw.Close()
	return b.Bytes()
}

func gz(b []byte) []byte {
	var o bytes.Buffer
	w := gzip.NewWriter(&o)
	w.Write(b)
	w.Close()
	return o.Bytes()
}

func opener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

func TestImportDockerSaveAndOCI(t *testing.T) {
	e := newEnv(t)
	e.user("alice")
	rp := e.repo("alice", "app", "private")
	c := &cred{"alice", pw}

	layer := mkTar(map[string][]byte{"hello.txt": []byte("hi")}, "hello.txt")
	cfg := fmt.Sprintf(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[%q]}}`, dg(layer))
	mf := `[{"Config":"cfg.json","RepoTags":["x:y"],"Layers":["abc/layer.tar"]}]`
	// manifest.json deliberately last, like real `docker save` output
	save := mkTar(map[string][]byte{"abc/layer.tar": layer, "cfg.json": []byte(cfg), "manifest.json": []byte(mf)}, "abc/layer.tar", "cfg.json", "manifest.json")
	digest, err := e.reg.ImportImage(e.ctx, rp, opener(save), "api", "v1")
	if err != nil {
		t.Fatal(err)
	}
	r, body := e.do(c, "GET", "/v2/alice/app/api/manifests/v1", nil)
	if r.StatusCode != 200 || r.Header.Get("Docker-Content-Digest") != digest || r.Header.Get("Content-Type") != registry.MediaOCIManifest {
		t.Fatalf("manifest %d %v", r.StatusCode, r.Header)
	}
	var m struct {
		Config struct{ Digest string }
		Layers []struct {
			Digest    string
			Size      int64
			MediaType string
		}
	}
	json.Unmarshal(body, &m)
	if m.Config.Digest != dg([]byte(cfg)) || len(m.Layers) != 1 || m.Layers[0].MediaType != registry.MediaOCILayerGzip {
		t.Fatalf("manifest body %s", body)
	}
	_, lb := e.do(c, "GET", "/v2/alice/app/api/blobs/"+m.Layers[0].Digest, nil)
	zr, err := gzip.NewReader(bytes.NewReader(lb))
	if err != nil {
		t.Fatal(err)
	}
	back, _ := io.ReadAll(zr)
	if !bytes.Equal(back, layer) || int64(len(lb)) != m.Layers[0].Size || dg(lb) != m.Layers[0].Digest {
		t.Fatal("layer blob is not the gzip of the layer tar / digest or size wrong")
	}

	// diff_id mismatch is rejected
	bad := mkTar(map[string][]byte{"abc/layer.tar": []byte("other layer"), "cfg.json": []byte(cfg), "manifest.json": []byte(mf)}, "abc/layer.tar", "cfg.json", "manifest.json")
	if _, err := e.reg.ImportImage(e.ctx, rp, opener(bad), "api", "bad"); err == nil || !strings.Contains(err.Error(), "diff_id") {
		t.Fatalf("diff_id mismatch accepted: %v", err)
	}
	if _, err := e.reg.ImportImage(e.ctx, rp, opener(mkTar(map[string][]byte{"x": nil}, "x")), "api", "v2"); err == nil {
		t.Fatal("random tar accepted")
	}

	// OCI layout with an already-gzipped layer: bytes and manifest digest are kept
	zl := gz(layer)
	ocfg := []byte(cfg)
	om := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"size":%d,"digest":%q},"layers":[{"mediaType":%q,"size":%d,"digest":%q}]}`,
		registry.MediaOCIManifest, registry.MediaOCIConfig, len(ocfg), dg(ocfg), registry.MediaOCILayerGzip, len(zl), dg(zl)))
	idx := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q,"size":%d}]}`, registry.MediaOCIManifest, dg(om), len(om))
	h := func(b []byte) string { return "blobs/sha256/" + strings.TrimPrefix(dg(b), "sha256:") }
	oci := mkTar(map[string][]byte{"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`), "index.json": []byte(idx), h(om): om, h(ocfg): ocfg, h(zl): zl},
		"oci-layout", "index.json", h(om), h(ocfg), h(zl))
	d2, err := e.reg.ImportImage(e.ctx, rp, opener(oci), "", "oci")
	if err != nil || d2 != dg(om) {
		t.Fatalf("oci import: %s %v", d2, err)
	}
	e.expect(c, "GET", "/v2/alice/app/blobs/"+dg(zl), nil, 200, "")
	e.expect(c, "GET", "/v2/alice/app/manifests/oci", nil, 200, "")
	// a corrupted blob (digest differs from the manifest) is rejected
	oci = mkTar(map[string][]byte{"index.json": []byte(idx), h(om): om, h(ocfg): ocfg, h(zl): []byte("corrupt")}, "index.json", h(om), h(ocfg), h(zl))
	if _, err := e.reg.ImportImage(e.ctx, rp, opener(oci), "", "oci2"); err == nil {
		t.Fatal("corrupt blob accepted")
	}
}
