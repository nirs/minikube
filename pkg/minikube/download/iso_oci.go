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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/blang/semver/v4"
	"github.com/distribution/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/klog/v2"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"

	"k8s.io/minikube/pkg/minikube/detect"
	"k8s.io/minikube/pkg/minikube/out"
)

const (
	// isoArtifactType is the artifact type of the manifest holding a minikube ISO.
	isoArtifactType = "application/vnd.io.k8s.minikube.iso.v1"

	// guestOS is the OS of the ISO which runs in the VM regardless of the host OS.
	guestOS = "linux"
)

// ociSource is an oci:// source resolved from the registry.
type ociSource struct {
	// source is the oci:// URL without tag or digest.
	source string

	// version is the ISO version from the index annotation.
	version string

	// index is the digest of the multi-platform index.
	index string
}

// isOCI tells if source is an oci:// URL. url.Parse makes the scheme lowercase.
func isOCI(source string) bool {
	u, err := url.Parse(source)
	return err == nil && u.Scheme == "oci"
}

// parseOCISource returns the registry reference of an oci:// source, like
// quay.io/minikube/iso:v1.40.0.
func parseOCISource(source string) (reference.Named, error) {
	u, err := url.Parse(source)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI URL %q: %w", source, err)
	}
	if u.Scheme != "oci" {
		return nil, fmt.Errorf("not an OCI source: %q", source)
	}
	ref := u.Host + u.Path
	parsed, err := reference.Parse(ref)
	if err != nil {
		return nil, fmt.Errorf("invalid registry reference %q: %w", ref, err)
	}
	named, ok := parsed.(reference.Named)
	if !ok {
		return nil, fmt.Errorf("invalid registry reference %q: missing repository", ref)
	}
	return named, nil
}

// newRepository returns the registry repository for ref.
func newRepository(ref string, useHTTP bool) (*remote.Repository, error) {
	repo, err := remote.NewRepository(ref)
	if err != nil {
		return nil, fmt.Errorf("invalid registry reference %q: %w", ref, err)
	}
	repo.PlainHTTP = useHTTP
	return repo, nil
}

// Resolved tells if an artifact contains all metadata for downloading. An
// artifact with oci:// sources needs the version to find the cache file, and
// the index digest to download the same image from all sources.
func (a *Artifact) Resolved() bool {
	if a.Version != "" && a.Digests != nil && a.Digests.Index != "" {
		return true
	}
	return !slices.ContainsFunc(a.Sources, isOCI)
}

// Resolve resolves the version and the index digest from the oci:// sources,
// and removes the tag or digest from the sources. A source that cannot be
// resolved is dropped. Fails if the sources do not refer to the same image, or
// no source is left.
func (a *Artifact) Resolve(ctx context.Context) error {
	version := a.Version
	var digests Digests
	if a.Digests != nil {
		digests = *a.Digests
	}

	var sources []string
	var errs []error
	for _, s := range a.Sources {
		if !isOCI(s) {
			sources = append(sources, s)
			continue
		}
		r, err := resolveOCI(ctx, s, version, digests.Index, a.UseHTTP)
		if err != nil {
			klog.Warningf("Unable to resolve %s: %v", s, err)
			errs = append(errs, fmt.Errorf("%s: %w", s, err))
			continue
		}
		if version == "" {
			version = r.version
		} else if r.version != version {
			return fmt.Errorf("%s: ISO version %s, want %s", s, r.version, version)
		}
		if digests.Index == "" {
			digests.Index = r.index
		} else if r.index != digests.Index {
			return fmt.Errorf("%s: index digest %s, want %s", s, r.index, digests.Index)
		}
		sources = append(sources, r.source)
	}
	if len(sources) == 0 {
		return fmt.Errorf("unable to resolve ISO sources: %w", errors.Join(errs...))
	}

	a.Version = version
	a.Sources = sources
	a.Digests = &digests
	return nil
}

// resolveOCI fetches the index of an oci:// source. A source without a tag or
// digest uses the index digest or the version, if known.
func resolveOCI(ctx context.Context, source, version, index string, useHTTP bool) (ociSource, error) {
	named, err := parseOCISource(source)
	if err != nil {
		return ociSource{}, err
	}
	ref := named.String()
	_, tagged := named.(reference.Tagged)
	_, digested := named.(reference.Digested)
	if !tagged && !digested {
		switch {
		case index != "":
			ref += "@" + index
		case version != "":
			ref += ":" + version
		default:
			return ociSource{}, fmt.Errorf("registry reference %q: missing tag or digest", ref)
		}
	}

	repo, err := newRepository(ref, useHTTP)
	if err != nil {
		return ociSource{}, err
	}
	desc, idx, err := fetchIndex(ctx, repo)
	if err != nil {
		return ociSource{}, err
	}
	ver, err := isoVersion(idx)
	if err != nil {
		return ociSource{}, err
	}
	return ociSource{
		source:  "oci://" + reference.TrimNamed(named).String(),
		version: ver,
		index:   desc.Digest.String(),
	}, nil
}

// ociReference returns the registry reference for downloading a resolved
// oci:// source, pinned to the index digest, like quay.io/minikube/iso@sha256:...
func ociReference(source string, iso Artifact) (string, error) {
	named, err := parseOCISource(source)
	if err != nil {
		return "", err
	}
	if iso.Digests == nil || iso.Digests.Index == "" {
		return "", fmt.Errorf("%q: missing index digest", source)
	}
	return reference.TrimNamed(named).String() + "@" + iso.Digests.Index, nil
}

// downloadOCI downloads the ISO for the host architecture from a resolved
// oci:// source to dst, verifying it against the layer digest.
func downloadOCI(ctx context.Context, source string, iso Artifact, dst string) error {
	ref, err := ociReference(source, iso)
	if err != nil {
		return err
	}
	repo, err := newRepository(ref, iso.UseHTTP)
	if err != nil {
		return err
	}

	_, index, err := fetchIndex(ctx, repo)
	if err != nil {
		return fmt.Errorf("%q: %w", ref, err)
	}
	desc, err := platformDescriptor(index, guestOS, runtime.GOARCH)
	if err != nil {
		return fmt.Errorf("%q: %w", ref, err)
	}
	manifest, err := fetchPlatformManifest(ctx, repo, desc)
	if err != nil {
		return fmt.Errorf("%q: %w", ref, err)
	}
	layer := manifest.Layers[0]
	if iso.Digests.Image != "" && layer.Digest.String() != iso.Digests.Image {
		return fmt.Errorf("%q: ISO digest %s, want %s", ref, layer.Digest, iso.Digests.Image)
	}

	rc, err := repo.Fetch(ctx, layer)
	if err != nil {
		return fmt.Errorf("fetch %s from %q: %w", layer.Digest, ref, err)
	}
	defer rc.Close()

	klog.Infof("Downloading: %s (%s) -> %s", ref, layer.Digest, dst)
	// Show the cache file name, like the http download.
	progress := trackProgress(filepath.Base(dst), layer.Size, rc)
	defer progress.Close()

	tmpDst := dst + ".download"
	if err := writeVerified(tmpDst, progress, layer); err != nil {
		os.Remove(tmpDst)
		return err
	}
	return os.Rename(tmpDst, dst)
}

// fetchIndex returns the descriptor and the index the repository reference
// points to. When the reference is a digest, oras verifies the index against it.
func fetchIndex(ctx context.Context, repo *remote.Repository) (ocispec.Descriptor, ocispec.Index, error) {
	desc, data, err := oras.FetchBytes(ctx, repo, repo.Reference.Reference, oras.DefaultFetchBytesOptions)
	if err != nil {
		return ocispec.Descriptor{}, ocispec.Index{}, fmt.Errorf("fetch index: %w", err)
	}
	if desc.MediaType != ocispec.MediaTypeImageIndex {
		return ocispec.Descriptor{}, ocispec.Index{}, fmt.Errorf("unsupported media type %q, want %q", desc.MediaType, ocispec.MediaTypeImageIndex)
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return ocispec.Descriptor{}, ocispec.Index{}, fmt.Errorf("parse index: %w", err)
	}
	return desc, index, nil
}

// isoVersion returns the ISO version from the index annotations. The version
// must be a semantic version, with or without a v prefix. It is returned with
// a v prefix, since it names the cache file.
func isoVersion(index ocispec.Index) (string, error) {
	version, ok := index.Annotations[ocispec.AnnotationVersion]
	if !ok {
		return "", fmt.Errorf("index has no %q annotation", ocispec.AnnotationVersion)
	}
	v, err := semver.Parse(strings.TrimPrefix(version, "v"))
	if err != nil {
		return "", fmt.Errorf("invalid %q annotation %q: %w", ocispec.AnnotationVersion, version, err)
	}
	return "v" + v.String(), nil
}

// platformDescriptor returns the descriptor of the manifest for goos/goarch in index.
func platformDescriptor(index ocispec.Index, goos, goarch string) (ocispec.Descriptor, error) {
	for _, m := range index.Manifests {
		if m.Platform != nil && m.Platform.OS == goos && m.Platform.Architecture == goarch {
			return m, nil
		}
	}
	return ocispec.Descriptor{}, fmt.Errorf("ISO build does not provide %s/%s", goos, goarch)
}

// fetchPlatformManifest returns the ISO manifest for desc, verified against the
// digest in desc.
func fetchPlatformManifest(ctx context.Context, repo *remote.Repository, desc ocispec.Descriptor) (ocispec.Manifest, error) {
	data, err := content.FetchAll(ctx, repo, desc)
	if err != nil {
		return ocispec.Manifest{}, fmt.Errorf("fetch manifest %s: %w", desc.Digest, err)
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return ocispec.Manifest{}, fmt.Errorf("parse manifest %s: %w", desc.Digest, err)
	}
	if manifest.ArtifactType != isoArtifactType {
		return ocispec.Manifest{}, fmt.Errorf("unsupported artifact type %q, want %q", manifest.ArtifactType, isoArtifactType)
	}
	if len(manifest.Layers) != 1 {
		return ocispec.Manifest{}, fmt.Errorf("want exactly 1 layer, got %d", len(manifest.Layers))
	}
	return manifest, nil
}

// writeVerified copies r to path and fails if the content does not match desc.
func writeVerified(path string, r io.Reader, desc ocispec.Descriptor) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	// Closes the file on errors. The close error is reported only on success below.
	defer f.Close()

	vr := content.NewVerifyReader(r, desc)
	if _, err := io.Copy(f, vr); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := vr.Verify(); err != nil {
		return fmt.Errorf("verify %s: %w", desc.Digest, err)
	}
	return f.Close()
}

// trackProgress shows the same progress output as download(). Closing the
// returned reader does not close r, which is managed by the caller.
func trackProgress(src string, size int64, r io.Reader) io.ReadCloser {
	rc := io.NopCloser(r)
	if !out.IsTerminal(os.Stdout) || detect.GithubActionRunner() {
		return rc
	}
	if out.JSON {
		return DefaultJSONOutput.TrackProgress(src, 0, size, rc)
	}
	return DefaultProgressBar.TrackProgress(src, 0, size, rc)
}
