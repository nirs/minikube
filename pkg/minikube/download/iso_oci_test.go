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
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/minikube/pkg/minikube/build"
)

// Test ISO images published for the OCI ISO design, see
// https://github.com/kubernetes/minikube/issues/24232
var testValid = build.Artifact{
	Version: "v1.40.0",
	Sources: []string{"oci://quay.io/minikube/test/iso"},
	Digests: build.Digests{
		Index: "sha256:b86365c6eaad9bf8db0a92b807e609fdf2b34261b1e8b67c253f788623186f11",
		Images: map[string]string{
			"amd64": "sha256:34991dc2250a452795c8c880adf0285efa04f019cb664b1634b06e4515a9ce00",
			"arm64": "sha256:c4e8efc346dd5add73475ea57924b8380bee7911443ef4d3ebfd1ceab5bcced3",
		},
	},
}

// testInvalid describes an older index without a version annotation.
var testInvalid = build.Artifact{
	Sources: []string{"oci://quay.io/minikube/test/iso"},
	Digests: build.Digests{
		Index: "sha256:04325e94128cd43d5a52cef51d9093e1473e88eb5d30239a14705e7509aa24be",
	},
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
		// url.Parse makes the scheme lowercase.
		{"uppercase scheme", "OCI://quay.io/minikube/iso"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.source)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ociReference(u, index)
			if err != nil {
				t.Fatal(err)
			}
			if want := "quay.io/minikube/iso@" + index; got != want {
				t.Errorf("ociReference() = %q, want %q", got, want)
			}
		})
	}
}

func TestOCIReferenceInvalid(t *testing.T) {
	repo := testValid.Sources[0]
	index := "sha256:" + sha256Hex("index")
	for _, tc := range []struct {
		name   string
		source string
		index  string
	}{
		{"missing index", repo, ""},
		{"invalid index", repo, "v1.40.0"},
		{"tagged source", repo + ":" + testValid.Version, index},
		{"digest in source", repo + "@" + testValid.Digests.Index, index},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.source)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := ociReference(u, tc.index); err == nil {
				t.Errorf("ociReference() = %q, want error", got)
			}
		})
	}
}

// TestArtifactResolve checks that the version and index digest are resolved
// from real registry sources, and that the sources are pinned to the same image.
func TestArtifactResolve(t *testing.T) {
	repo := testValid.Sources[0]
	for _, tc := range []struct {
		name    string
		sources []string
		want    []string
	}{
		{
			name:    "tag",
			sources: []string{repo + ":" + testValid.Version},
			want:    []string{repo},
		},
		{
			name:    "digest",
			sources: []string{repo + "@" + testValid.Digests.Index},
			want:    []string{repo},
		},
		{
			// All sources must be the same image.
			name: "multiple sources",
			sources: []string{
				repo + ":" + testValid.Version,
				repo + "@" + testValid.Digests.Index,
			},
			want: []string{repo, repo},
		},
		{
			// The registry does not exist, so the source is dropped.
			name: "first source unreachable",
			sources: []string{
				"oci://registry.invalid/minikube/iso:" + testValid.Version,
				repo + "@" + testValid.Digests.Index,
			},
			want: []string{repo},
		},
		{
			// There is nothing to resolve for https sources.
			name: "https and oci",
			sources: []string{
				"https://example.com/minikube.iso",
				repo + "@" + testValid.Digests.Index,
			},
			want: []string{"https://example.com/minikube.iso", repo},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iso := Artifact{Sources: tc.sources}
			if err := iso.Resolve(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := Artifact{
				Version: testValid.Version,
				Sources: tc.want,
				Digests: &Digests{Index: testValid.Digests.Index},
			}
			if !reflect.DeepEqual(iso, want) {
				t.Fatalf("Resolve() =\n%+v %+v\nwant\n%+v %+v", iso, iso.Digests, want, want.Digests)
			}
			// The resolved sources no longer have a tag or digest to look up.
			if err := iso.Resolve(context.Background()); err != nil {
				t.Fatalf("second Resolve(): %v", err)
			}
			if !reflect.DeepEqual(iso, want) {
				t.Errorf("second Resolve() =\n%+v %+v\nwant\n%+v %+v", iso, iso.Digests, want, want.Digests)
			}
		})
	}
}

func TestArtifactResolveHTTPFallback(t *testing.T) {
	iso := Artifact{Sources: []string{
		testInvalid.Sources[0] + "@" + testInvalid.Digests.Index,
		testISOURL,
	}}
	if err := iso.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := Artifact{Sources: []string{testISOURL}}
	if !reflect.DeepEqual(iso, want) {
		t.Errorf("Resolve() = %+v, want %+v", iso, want)
	}
}

func TestArtifactResolveMalformedURL(t *testing.T) {
	iso := Artifact{Sources: []string{
		"https://example.com/%zz",
		testISOURL,
	}}
	if err := iso.Resolve(context.Background()); err == nil {
		t.Fatal("Resolve() succeeded with a malformed URL")
	}
}

func TestArtifactResolveDigestsWithoutVersion(t *testing.T) {
	iso := Artifact{
		Sources: []string{testISOURL},
		Digests: &Digests{Image: "sha256:" + sha256Hex("image")},
	}
	if err := iso.Resolve(context.Background()); err == nil {
		t.Fatal("Resolve() succeeded with digests but no version")
	}
}

// TestArtifactResolveInvalid checks that resolving fails when no source can be resolved.
func TestArtifactResolveInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		iso  Artifact
	}{
		{
			// There is no version or digest to select the image.
			name: "missing tag",
			iso:  Artifact{Sources: []string{testValid.Sources[0]}},
		},
		{
			// The registry does not exist.
			name: "unreachable",
			iso:  Artifact{Sources: []string{"oci://registry.invalid/minikube/iso:" + testValid.Version}},
		},
		{
			// The cache file cannot be named without the version annotation.
			name: "missing version",
			iso: Artifact{Sources: []string{
				testInvalid.Sources[0] + "@" + testInvalid.Digests.Index,
			}},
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
	wantDigest, ok := testValid.Digests.Images[runtime.GOARCH]
	if !ok {
		t.Skipf("skipping, the test image has no ISO for %s", runtime.GOARCH)
	}
	setupTestMiniHome(t)

	source := testValid.Sources[0] + "@" + testValid.Digests.Index
	got, err := ISO(Artifact{Sources: []string{source}})
	if err != nil {
		t.Fatalf("failed to download %s: %v", source, err)
	}

	isoPath := isoCachePath(testValid.Version)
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

	source := testInvalid.Sources[0] + "@" + testInvalid.Digests.Index
	got, err := ISO(Artifact{Sources: []string{source}})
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
