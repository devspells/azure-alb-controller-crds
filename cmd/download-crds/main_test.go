package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const validCRD = `---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: routepolicies.alb.networking.azure.io
spec:
  group: alb.networking.azure.io
  names:
    plural: routepolicies
`

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// failingLayer returns a complete tar stream followed by an error, the way a
// layer whose digest check fails at EOF behaves.
type failingLayer struct{ v1.Layer }

type errAfter struct{ r io.Reader }

func (e errAfter) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		return n, errors.New("verifying layer: digest mismatch")
	}
	return n, err
}

func (l failingLayer) Uncompressed() (io.ReadCloser, error) {
	rc, err := l.Layer.Uncompressed()
	if err != nil {
		return nil, err
	}
	return io.NopCloser(errAfter{rc}), nil
}

func image(t *testing.T, layers ...v1.Layer) v1.Image {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func layer(t *testing.T, files map[string]string) v1.Layer {
	return static.NewLayer(tarOf(t, files), types.OCIUncompressedLayer)
}

func TestCRDsFromImage(t *testing.T) {
	img := image(t,
		layer(t, map[string]string{"crds/agc/alb.networking.azure.io_routepolicies.yaml": validCRD, "other.txt": "x"}),
	)
	crds, err := crdsFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	if len(crds) != 1 || string(crds["alb.networking.azure.io_routepolicies.yaml"]) != validCRD {
		t.Fatalf("unexpected result: %v", crds)
	}
}

func TestCRDsFromImageSurfacesLayerErrors(t *testing.T) {
	img := image(t,
		layer(t, map[string]string{"crds/alb.networking.azure.io_routepolicies.yaml": validCRD}),
		failingLayer{layer(t, map[string]string{"other.txt": "x"})},
	)
	if _, err := crdsFromImage(img); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected digest error, got %v", err)
	}
}

func TestCRDsFromImageRejectsOddNames(t *testing.T) {
	img := image(t, layer(t, map[string]string{`crds/alb.networking.azure.io_\..\..\x.yaml`: validCRD}))
	if _, err := crdsFromImage(img); err == nil {
		t.Fatal("expected error for name with backslashes")
	}
}

func TestValidateCRDRejects(t *testing.T) {
	cases := map[string]string{
		"two documents": validCRD + "---\nkind: ClusterRoleBinding\n",
		"wrong group":   strings.Replace(validCRD, "  group: alb.networking.azure.io", "  group: evil.example.com", 1),
		"decoy group": strings.Replace(validCRD, "spec:\n  group: alb.networking.azure.io",
			"spec:\n  group: evil.example.com", 1) + "extra:\n  group: alb.networking.azure.io\n",
		"duplicate key": validCRD + "spec:\n  group: alb.networking.azure.io\n",
		"wrong name":    strings.Replace(validCRD, "name: routepolicies.", "name: other.", 1),
		"wrong kind":    strings.Replace(validCRD, "kind: CustomResourceDefinition", "kind: ConfigMap", 1),
		"webhook":       validCRD + "  conversion:\n    strategy: Webhook\n",
	}
	for name, content := range cases {
		if err := validateCRD("x.yaml", []byte(content)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLatestPatches(t *testing.T) {
	got := latestPatches([]string{"0.8.4", "1.10.9", "1.10.41", "1.9.16", "1.11.1", "latest", "1.11.8", "1.2.3x"})
	want := map[string]string{"1.9": "1.9.16", "1.10": "1.10.41", "1.11": "1.11.8"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %s, want %s", k, got[k], v)
		}
	}
}

// TestCommittedCRDsAreValid checks every CRD in the repository against the
// same validation the downloader applies.
func TestCommittedCRDsAreValid(t *testing.T) {
	files, err := filepath.Glob("../../*/alb.networking.azure.io_*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Skip("no CRDs in repository")
	}
	for _, f := range files {
		content, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateCRD(f, content); err != nil {
			t.Error(err)
		}
		if !crdNameRE.MatchString(filepath.Base(f)) {
			t.Errorf("%s: name does not match %s", f, crdNameRE)
		}
	}
}
