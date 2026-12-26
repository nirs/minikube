/*
Copyright 2026 The Kubernetes Authors All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Test ISO images published for the OCI ISO design, see
// https://github.com/kubernetes/minikube/issues/24232
const (
	// testOCIISORepo is the repository of the test images.
	testOCIISORepo = "oci://quay.io/minikube/test/iso"

	// testOCIISOIndex is the index digest of testOCIISO.
	testOCIISOIndex = "sha256:b86365c6eaad9bf8db0a92b807e609fdf2b34261b1e8b67c253f788623186f11"

	// testOCIISO is a multi-platform index with the version annotation.
	testOCIISO = testOCIISORepo + "@" + testOCIISOIndex

	// testOCIISOVersion is the version annotation of testOCIISO.
	testOCIISOVersion = "v1.40.0"

	// testOCIISONoVersion is an older index without the version annotation.
	testOCIISONoVersion = "oci://quay.io/minikube/test/iso@sha256:04325e94128cd43d5a52cef51d9093e1473e88eb5d30239a14705e7509aa24be"
)

// testOCIISODigests are the ISO layer digests in testOCIISO.
var testOCIISODigests = map[string]string{
	"amd64": "sha256:34991dc2250a452795c8c880adf0285efa04f019cb664b1634b06e4515a9ce00",
	"arm64": "sha256:c4e8efc346dd5add73475ea57924b8380bee7911443ef4d3ebfd1ceab5bcced3",
}

func TestPlatformDescriptor(t *testing.T) {
	amd64 := ocispec.Descriptor{Digest: "sha256:aaaa", Platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"}}
	arm64 := ocispec.Descriptor{Digest: "sha256:bbbb", Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"}}
	noPlatform := ocispec.Descriptor{Digest: "sha256:cccc"}
	index := ocispec.Index{Manifests: []ocispec.Descriptor{noPlatform, amd64, arm64}}

	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct {
			os, arch string
			want     ocispec.Descriptor
		}{
			{"linux", "amd64", amd64},
			{"linux", "arm64", arm64},
		} {
			got, err := platformDescriptor(index, tc.os, tc.arch)
			if err != nil {
				t.Fatalf("platformDescriptor(%s/%s) failed: %v", tc.os, tc.arch, err)
			}
			if got.Digest != tc.want.Digest {
				t.Errorf("platformDescriptor(%s/%s) = %s, want %s", tc.os, tc.arch, got.Digest, tc.want.Digest)
			}
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for _, tc := range []struct{ os, arch string }{
			{"linux", "s390x"},
			{"darwin", "arm64"},
		} {
			if got, err := platformDescriptor(index, tc.os, tc.arch); err == nil {
				t.Errorf("platformDescriptor(%s/%s) = %s, want error", tc.os, tc.arch, got.Digest)
			}
		}
	})
}

// TestISOVersion checks that the version annotation must be a semantic
// version, and is returned with a v prefix since it names the cache file.
func TestISOVersion(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		for version, want := range map[string]string{
			"v1.40.0":                  "v1.40.0",
			"1.40.0":                   "v1.40.0",
			"v1.39.0-1797028166-24224": "v1.39.0-1797028166-24224",
		} {
			index := ocispec.Index{Annotations: map[string]string{ocispec.AnnotationVersion: version}}
			got, err := isoVersion(index)
			if err != nil {
				t.Fatalf("isoVersion(%q) failed: %v", version, err)
			}
			if got != want {
				t.Errorf("isoVersion(%q) = %q, want %q", version, got, want)
			}
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for name, annotations := range map[string]map[string]string{
			"missing":    nil,
			"empty":      {ocispec.AnnotationVersion: ""},
			"not semver": {ocispec.AnnotationVersion: "v1.40"},
			"path":       {ocispec.AnnotationVersion: "v1.40.0/../../evil"},
			"backslash":  {ocispec.AnnotationVersion: `v1.40.0\evil`},
		} {
			index := ocispec.Index{Annotations: annotations}
			if got, err := isoVersion(index); err == nil {
				t.Errorf("%s: isoVersion() = %q, want error", name, got)
			}
		}
	})
}

// TestOCIReference checks that downloads from a resolved source are pinned to
// the index digest, so all sources download the same image.
func TestOCIReference(t *testing.T) {
	index := "sha256:" + sha256Hex("index")
	for _, tc := range []struct {
		name   string
		source string
	}{
		{"repository", "oci://quay.io/minikube/iso"},
		// A tag would be resolved again by the registry, and may point to another image.
		{"tag", "oci://quay.io/minikube/iso:v1.40.0"},
		// url.Parse makes the scheme lowercase.
		{"uppercase scheme", "OCI://quay.io/minikube/iso"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iso := Artifact{Version: "v1.40.0", Sources: []string{tc.source}, Digests: &Digests{Index: index}}
			got, err := ociReference(tc.source, iso)
			if err != nil {
				t.Fatal(err)
			}
			if want := "quay.io/minikube/iso@" + index; got != want {
				t.Errorf("ociReference() = %q, want %q", got, want)
			}
		})
	}
}

// TestOCIReferenceMissingIndex checks that an unresolved source is not
// downloaded, since the image is not pinned to the index digest.
func TestOCIReferenceMissingIndex(t *testing.T) {
	iso := Artifact{Version: "v1.40.0", Sources: []string{"oci://quay.io/minikube/iso"}}
	if got, err := ociReference(iso.Sources[0], iso); err == nil {
		t.Errorf("ociReference() = %q, want error", got)
	}
}

// TestArtifactResolved checks which artifacts must be resolved from the
// registry before downloading.
func TestArtifactResolved(t *testing.T) {
	index := &Digests{Index: "sha256:" + sha256Hex("index")}
	for _, tc := range []struct {
		name string
		iso  Artifact
		want bool
	}{
		{"https", Artifact{Sources: []string{"https://example.com/minikube.iso"}}, true},
		{"file", Artifact{Sources: []string{"file:///minikube.iso"}}, true},
		{"oci with version and index", Artifact{Version: "v1.40.0", Sources: []string{"oci://quay.io/minikube/iso"}, Digests: index}, true},
		{"oci tag", Artifact{Sources: []string{"oci://quay.io/minikube/iso:v1.40.0"}}, false},
		{"oci without index", Artifact{Version: "v1.40.0", Sources: []string{"oci://quay.io/minikube/iso"}}, false},
		{"oci without version", Artifact{Sources: []string{"oci://quay.io/minikube/iso"}, Digests: index}, false},
		// url.Parse makes the scheme lowercase.
		{"uppercase oci", Artifact{Sources: []string{"OCI://quay.io/minikube/iso:v1.40.0"}}, false},
		{"https and oci", Artifact{Sources: []string{"https://example.com/minikube.iso", "oci://quay.io/minikube/iso:v1.40.0"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.iso.Resolved(); got != tc.want {
				t.Errorf("Resolved() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestArtifactResolve checks that the version and index digest are resolved
// from real registry sources, and that the sources are pinned to the same image.
func TestArtifactResolve(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sources []string
		want    []string
	}{
		{
			name:    "tag",
			sources: []string{testOCIISORepo + ":" + testOCIISOVersion},
			want:    []string{testOCIISORepo},
		},
		{
			name:    "digest",
			sources: []string{testOCIISO},
			want:    []string{testOCIISORepo},
		},
		{
			// All sources must be the same image.
			name:    "multiple sources",
			sources: []string{testOCIISORepo + ":" + testOCIISOVersion, testOCIISO},
			want:    []string{testOCIISORepo, testOCIISORepo},
		},
		{
			// The registry does not exist, so the source is dropped.
			name:    "first source unreachable",
			sources: []string{"oci://registry.invalid/minikube/iso:" + testOCIISOVersion, testOCIISO},
			want:    []string{testOCIISORepo},
		},
		{
			// There is nothing to resolve for https sources.
			name:    "https and oci",
			sources: []string{"https://example.com/minikube.iso", testOCIISO},
			want:    []string{"https://example.com/minikube.iso", testOCIISORepo},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iso := Artifact{Sources: tc.sources}
			if err := iso.Resolve(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := Artifact{
				Version: testOCIISOVersion,
				Sources: tc.want,
				Digests: &Digests{Index: testOCIISOIndex},
			}
			if !reflect.DeepEqual(iso, want) {
				t.Errorf("Resolve() =\n%+v %+v\nwant\n%+v %+v", iso, iso.Digests, want, want.Digests)
			}
		})
	}
}

// TestArtifactResolveInvalid checks that resolving fails if the sources are not
// the same image, or no source can be resolved.
func TestArtifactResolveInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		iso  Artifact
	}{
		{
			// The image has version v1.40.0.
			name: "version mismatch",
			iso:  Artifact{Version: "v1.39.0", Sources: []string{testOCIISO}},
		},
		{
			// The image has another index digest.
			name: "index mismatch",
			iso:  Artifact{Sources: []string{testOCIISO}, Digests: &Digests{Index: "sha256:" + sha256Hex("other")}},
		},
		{
			// There is no version or digest to select the image.
			name: "missing tag",
			iso:  Artifact{Sources: []string{testOCIISORepo}},
		},
		{
			// The registry does not exist.
			name: "unreachable",
			iso:  Artifact{Sources: []string{"oci://registry.invalid/minikube/iso:" + testOCIISOVersion}},
		},
		{
			// The cache file cannot be named without the version annotation.
			name: "missing version",
			iso:  Artifact{Sources: []string{testOCIISONoVersion}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.iso.Resolve(context.Background()); err == nil {
				t.Errorf("Resolve() = %+v, want error", tc.iso)
			}
		})
	}
}

// TestISOOCICached checks that a cached ISO is used for a resolved OCI source
// without accessing the registry, so minikube can start offline.
func TestISOOCICached(t *testing.T) {
	setupTestMiniHome(t)
	dst := isoCachePath("v1.40.0")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("cached"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The registry does not exist, so accessing it fails the test. url.Parse
	// makes the scheme lowercase, so both sources are OCI sources.
	for _, source := range []string{
		"oci://registry.invalid/minikube/iso",
		"OCI://registry.invalid/minikube/iso",
	} {
		t.Run(source, func(t *testing.T) {
			iso := Artifact{
				Version: "v1.40.0",
				Sources: []string{source},
				Digests: &Digests{Index: "sha256:" + sha256Hex("index")},
			}
			got, err := ISO(iso)
			if err != nil {
				t.Fatal(err)
			}
			if want := fileURI(dst); got != want {
				t.Errorf("ISO() = %q, want %q", got, want)
			}
		})
	}
}

// TestISOOCIMissingTag checks that ISO() fails for a --iso-url source without
// a tag or digest, before accessing the registry or the http downloader.
func TestISOOCIMissingTag(t *testing.T) {
	setupTestMiniHome(t)
	DownloadMock = func(_, _ string) error {
		return errors.New("OCI sources must not use the http download")
	}

	iso := Artifact{Sources: []string{"oci://quay.io/minikube/iso"}}
	if got, err := ISO(iso); err == nil {
		t.Errorf("ISO() = %q, want error", got)
	}
}

// TestISOFromRegistry checks that the ISO for the host architecture is pulled
// from a multi-platform index in a real registry, verified, and cached under
// the version from the index annotation.
func TestISOFromRegistry(t *testing.T) {
	wantDigest, ok := testOCIISODigests[runtime.GOARCH]
	if !ok {
		t.Skipf("skipping, the test image has no ISO for %s", runtime.GOARCH)
	}
	setupTestMiniHome(t)

	got, err := ISO(Artifact{Sources: []string{testOCIISO}})
	if err != nil {
		t.Fatalf("failed to download %s: %v", testOCIISO, err)
	}

	isoPath := isoCachePath(testOCIISOVersion)
	if want := fileURI(isoPath); got != want {
		t.Errorf("ISO() = %q, want %q", got, want)
	}

	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatalf("failed to open ISO: %v", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("failed to read ISO: %v", err)
	}
	if gotDigest := "sha256:" + hex.EncodeToString(h.Sum(nil)); gotDigest != wantDigest {
		t.Errorf("ISO digest = %s, want %s", gotDigest, wantDigest)
	}
}

// TestISOFromRegistryMissingVersion checks that an index without the version
// annotation fails, since the cache file cannot be named.
func TestISOFromRegistryMissingVersion(t *testing.T) {
	setupTestMiniHome(t)

	got, err := ISO(Artifact{Sources: []string{testOCIISONoVersion}})
	if err == nil {
		t.Fatalf("ISO() = %q, want error", got)
	}

	const want = `index has no "org.opencontainers.image.version" annotation`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("ISO() error = %q, want error containing %q", err, want)
	}
}

// sha256Hex returns a valid sha256 hex digest for test references.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
