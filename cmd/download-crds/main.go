// Command download-crds downloads the ALB Controller CRDs from the
// alb-controller-crds image on MCR.
//
// There is one folder per feature version (major.minor, e.g. 1.11) in the
// output directory (default: the current directory, i.e. run it from the
// repository root). It holds every alb.networking.azure.io CRD of the latest
// patch release of that feature version; patch releases do not change the
// CRD schemas.
//
// Usage:
//
//	go run ./cmd/download-crds [-force] [-dir DIR] [FEATURE_VERSION ...]
//
// FEATURE_VERSION is one or more feature versions (e.g. 1.11); default is
// every feature version on MCR. Versions before 1.0 are skipped. -force
// re-downloads feature versions whose folder already exists.
//
// Registry access, platform selection, digest verification and layer
// flattening (including OCI whiteouts) are done by go-containerregistry.
package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"gopkg.in/yaml.v3"
)

const (
	repository = "mcr.microsoft.com/application-lb/images/alb-controller-crds"
	crdGroup   = "alb.networking.azure.io"
	minVersion = "1.0"
	maxCRDSize = 10 << 20
)

var (
	platform = &v1.Platform{OS: "linux", Architecture: "amd64"}
	// Numbers without leading zeros, so equal versions are equal strings.
	versionRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	featureRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	// Only plain file names are accepted, so a name can never point outside
	// the version folder (no separators, no "..", on any OS).
	crdNameRE = regexp.MustCompile(`^alb\.networking\.azure\.io_[a-z0-9-]+\.yaml$`)

	// The public image is pulled anonymously: local registry credentials are
	// never used or sent.
	craneOpts = []crane.Option{crane.WithAuth(authn.Anonymous)}
)

// extractCRDs pulls the image and returns the content of every matching CRD,
// keyed by file name.
func extractCRDs(version string) (map[string][]byte, error) {
	img, err := crane.Pull(repository+":"+version, append(craneOpts, crane.WithPlatform(platform))...)
	if err != nil {
		return nil, err
	}
	return crdsFromImage(img)
}

// crdsFromImage returns the content of every ALB CRD in img, keyed by file name.
func crdsFromImage(img v1.Image) (map[string][]byte, error) {
	// Extract flattens all layers into a single tar stream with whiteouts
	// applied. Layer digests are verified while the stream is read; an error
	// between tar entries can surface only after the tar end marker, so the
	// stream is drained to the end below.
	fs := mutate.Extract(img)
	defer fs.Close()

	crds := map[string][]byte{}
	tr := tar.NewReader(fs)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read image: %w", err)
		}
		name := path.Base(hdr.Name)
		if !strings.HasPrefix(name, crdGroup+"_") || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		if !crdNameRE.MatchString(name) {
			return nil, fmt.Errorf("unexpected CRD file name %q in the image", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s is not a regular file in the image", hdr.Name)
		}
		if hdr.Size > maxCRDSize {
			return nil, fmt.Errorf("%s is too large (%d bytes)", hdr.Name, hdr.Size)
		}
		content, err := io.ReadAll(io.LimitReader(tr, maxCRDSize+1))
		if err != nil {
			return nil, fmt.Errorf("cannot read image: %w", err)
		}
		if prev, ok := crds[name]; ok && !bytes.Equal(prev, content) {
			return nil, fmt.Errorf("conflicting copies of %s in image", name)
		}
		if err := validateCRD(name, content); err != nil {
			return nil, err
		}
		crds[name] = content
	}
	if _, err := io.Copy(io.Discard, fs); err != nil {
		return nil, fmt.Errorf("cannot read image: %w", err)
	}
	if len(crds) == 0 {
		return nil, errors.New("no CRDs found in image")
	}
	return crds, nil
}

type crdDoc struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Group string `yaml:"group"`
		Names struct {
			Plural string `yaml:"plural"`
		} `yaml:"names"`
		Conversion *struct {
			Strategy string `yaml:"strategy"`
		} `yaml:"conversion"`
	} `yaml:"spec"`
}

// validateCRD checks that content is exactly one apiextensions.k8s.io/v1 CRD
// of the ALB group, without a conversion webhook.
func validateCRD(name string, content []byte) error {
	if !utf8.Valid(content) {
		return fmt.Errorf("%s is not UTF-8", name)
	}
	dec := yaml.NewDecoder(bytes.NewReader(content))
	var doc crdDoc
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("%s is not valid YAML: %w", name, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%s contains more than one YAML document", name)
	}
	fail := func(field string) error {
		return fmt.Errorf("%s is not an %s CRD (%s check failed)", name, crdGroup, field)
	}
	switch {
	case doc.APIVersion != "apiextensions.k8s.io/v1":
		return fail("apiVersion")
	case doc.Kind != "CustomResourceDefinition":
		return fail("kind")
	case doc.Spec.Group != crdGroup:
		return fail("spec.group")
	case doc.Spec.Names.Plural == "" || doc.Metadata.Name != doc.Spec.Names.Plural+"."+crdGroup:
		return fail("metadata.name")
	case doc.Spec.Conversion != nil && doc.Spec.Conversion.Strategy != "" && doc.Spec.Conversion.Strategy != "None":
		return fail("spec.conversion")
	}
	return nil
}

// downloadFeature writes the CRDs of image tag into the folder of its
// feature version.
func downloadFeature(feature, tag, outDir string, force bool) (string, error) {
	target := filepath.Join(outDir, feature)
	if _, err := os.Stat(target); err == nil && !force {
		return fmt.Sprintf("folder exists, skipped (latest release is %s; use -force to refresh)", tag), nil
	}

	crds, err := extractCRDs(tag)
	if err != nil {
		return "", err
	}
	if err := replaceDir(outDir, target, crds); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d CRDs from %s written to %s/", len(crds), tag, feature), nil
}

// replaceDir writes crds into a staging folder and swaps it in for target,
// restoring the old folder if the swap fails.
func replaceDir(outDir, target string, crds map[string][]byte) error {
	base := filepath.Base(target)
	staging, err := os.MkdirTemp(outDir, "."+base+"-")
	if err != nil {
		return err
	}
	if err := writeFiles(staging, crds); err != nil {
		os.RemoveAll(staging)
		return err
	}

	backup := ""
	if _, err := os.Stat(target); err == nil {
		dir, err := os.MkdirTemp(outDir, "."+base+"-old-")
		if err == nil {
			err = os.Remove(dir)
		}
		if err == nil {
			err = os.Rename(target, dir)
		}
		if err != nil {
			os.RemoveAll(staging)
			return err
		}
		backup = dir
	}
	if err := os.Rename(staging, target); err != nil {
		os.RemoveAll(staging)
		if backup != "" {
			if rerr := os.Rename(backup, target); rerr != nil {
				return fmt.Errorf("%w; previous folder left at %s: %v", err, backup, rerr)
			}
		}
		return err
	}
	if backup != "" {
		return os.RemoveAll(backup)
	}
	return nil
}

func writeFiles(dir string, crds map[string][]byte) error {
	for name, content := range crds {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, content, 0o644); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o644); err != nil {
			return err
		}
	}
	return os.Chmod(dir, 0o755)
}

func compareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return cmp.Compare(x, y)
		}
	}
	return cmp.Compare(len(pa), len(pb))
}

func featureOf(tag string) string {
	return tag[:strings.LastIndex(tag, ".")]
}

// latestPatches maps each feature version (major.minor) from minVersion on to
// its latest patch release. Tags that are not N.N.N are ignored.
func latestPatches(tags []string) map[string]string {
	latest := map[string]string{}
	for _, tag := range tags {
		if !versionRE.MatchString(tag) {
			continue
		}
		feature := featureOf(tag)
		if compareVersions(feature, minVersion) < 0 {
			continue
		}
		if cur, ok := latest[feature]; !ok || compareVersions(tag, cur) > 0 {
			latest[feature] = tag
		}
	}
	return latest
}

func main() {
	force := flag.Bool("force", false, "re-download feature versions whose folder already exists")
	outDir := flag.String("dir", ".", "directory to write the feature version folders to")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"Usage: download-crds [-force] [-dir DIR] [FEATURE_VERSION ...]\n\n"+
				"Downloads the %s CRDs of the latest patch release of each\n"+
				"FEATURE_VERSION (e.g. 1.11; default: all on MCR) into DIR/FEATURE_VERSION.\n"+
				"Versions before %s are skipped.\n\n", crdGroup, minVersion)
		flag.PrintDefaults()
	}
	flag.Parse()
	os.Exit(run(*force, *outDir, flag.Args()))
}

func run(force bool, outDir string, args []string) int {
	if info, err := os.Stat(outDir); err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "error: %s is not a directory\n", outDir)
		return 1
	}

	tags, err := crane.ListTags(repository, craneOpts...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	latest := latestPatches(tags)
	if len(latest) == 0 {
		fmt.Fprintln(os.Stderr, "error: registry returned no usable tags")
		return 1
	}

	var failed []string
	features := args
	if len(features) == 0 {
		for feature := range latest {
			features = append(features, feature)
		}
	}
	var selected []string
	for _, feature := range features {
		switch {
		case !featureRE.MatchString(feature):
			fmt.Fprintf(os.Stderr, "%s: not a feature version (expected N.N), skipped\n", feature)
			failed = append(failed, feature)
		case compareVersions(feature, minVersion) < 0:
			fmt.Fprintf(os.Stderr, "%s: before %s, skipped\n", feature, minVersion)
		case latest[feature] == "":
			fmt.Fprintf(os.Stderr, "%s: no release found\n", feature)
			failed = append(failed, feature)
		default:
			selected = append(selected, feature)
		}
	}
	slices.SortFunc(selected, compareVersions)
	selected = slices.Compact(selected)

	for _, feature := range selected {
		msg, err := downloadFeature(feature, latest[feature], outDir, force)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: error: %v\n", feature, err)
			failed = append(failed, feature)
			continue
		}
		fmt.Printf("%s: %s\n", feature, msg)
	}

	if len(failed) > 0 {
		fmt.Fprintf(os.Stderr, "Failed: %s\n", strings.Join(failed, " "))
		return 1
	}
	return 0
}
