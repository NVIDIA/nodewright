// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package releasepolicy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cliCommitTime is the tagged commit's time in the fake repository; every
// timestamp the push step writes must be this one.
var cliCommitTime = time.Date(2026, 10, 30, 23, 53, 21, 0, time.UTC)

// Exercise the real Make recipe and release workflow with a local, digest-keyed
// stand-in for ORAS. Follow each descriptor from the index to the exact archive.
func TestCLIPushBuildsReproducibleImageLayers(t *testing.T) {
	t.Parallel()
	workflow := loadWorkflow(t, cliReleasePath)
	job := workflow.publishingJob(t).Job
	assets := workflow.steps().named(t, "Resolve published asset names")
	push := job.Steps.named(t, "Push the CLI artifact index")
	bash := bashWithAssociativeArrays(t)
	requireJQ(t)

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatalf("create fake bin: %v", err)
	}
	linkGNUTar(t, bin)
	for _, tool := range []string{"gzip", "sha256sum", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found: %v", tool, err)
		}
	}
	writeExecutable(t, filepath.Join(bin, "oras"), fakeRecordingOras)
	writeExecutable(t, filepath.Join(bin, "timeout"), passthroughTimeout)

	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	stamp := cliCommitTime.Format(time.RFC3339)
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "--allow-empty", "-m", "release"},
	} {
		command := exec.Command("git", args...)
		command.Dir = repo
		command.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
		if combined, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, combined)
		}
	}

	for _, file := range []string{"Makefile", "deps.mk", "go.mod"} {
		writeFile(t, filepath.Join(repo, file), readRepoFile(t, "operator/"+file))
	}

	const version = "v0.6.0"
	run := func() string {
		t.Helper()
		dst := t.TempDir()
		dist := filepath.Join(repo, "dist")
		if err := os.MkdirAll(dist, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, platform := range strings.Fields(cliPlatforms) {
			raw := "nodewright_" + version + "_" + strings.ReplaceAll(platform, "/", "_")
			if strings.HasPrefix(platform, "windows/") {
				raw += ".exe"
			}
			writeFile(t, filepath.Join(dist, raw), "binary for "+platform)
		}
		for _, script := range []string{"make cli-release-archives CLI_VERSION=" + version, assets.Run, push.Run} {
			command := exec.Command(bash, "-c", script)
			command.Dir = repo
			command.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"REGISTRY=ghcr.io", "IMAGE_NAME=NVIDIA/nodewright", "VERSION="+version,
				"ARCHIVES="+dist, "GITHUB_SHA=HEAD",
				"GITHUB_OUTPUT="+filepath.Join(dst, "github-output"), "RUNNER_TEMP="+dst,
			)
			if combined, err := command.CombinedOutput(); err != nil {
				t.Fatalf("CLI packaging failed: %v\n%s", err, combined)
			}
		}
		return dst
	}

	first, second := run(), run()
	root := readFile(t, filepath.Join(first, "published.json"))
	if !bytes.Equal(root, readFile(t, filepath.Join(second, "published.json"))) {
		t.Fatal("a retry would move the release tag off the signed index")
	}
	var index struct {
		MediaType, ArtifactType string
		Annotations             map[string]string
		Manifests               []ociIndexEntry
	}
	if err := json.Unmarshal(root, &index); err != nil {
		t.Fatal(err)
	}
	if index.MediaType != "application/vnd.oci.image.index.v1+json" || index.ArtifactType != "" ||
		index.Annotations["com.nvidia.artifact.type"] != "application/vnd.nvidia.binary.v1" ||
		index.Annotations["org.opencontainers.image.version"] != version ||
		index.Annotations["org.opencontainers.image.created"] != stamp {
		t.Fatalf("wrong release metadata: %s", root)
	}
	remaining := map[string]bool{}
	for _, platform := range strings.Fields(cliPlatforms) {
		remaining[platform] = true
	}
	for _, descriptor := range index.Manifests {
		platform := descriptor.Platform.OS + "/" + descriptor.Platform.Architecture
		if !remaining[platform] {
			t.Fatalf("unexpected or duplicate platform %s", platform)
		}
		delete(remaining, platform)
		name := "nodewright"
		if descriptor.Platform.OS == "windows" {
			name += ".exe"
		}
		if descriptor.MediaType != "application/vnd.oci.image.manifest.v1+json" || descriptor.ArtifactType != "" || descriptor.Annotations["com.nvidia.binary.path"] != name {
			t.Fatalf("invalid descriptor: %+v", descriptor)
		}
		var manifest ociManifest
		if err := json.Unmarshal(readFile(t, filepath.Join(first, descriptor.Digest)), &manifest); err != nil {
			t.Fatal(err)
		}
		if manifest.MediaType != descriptor.MediaType || manifest.ArtifactType != "" || manifest.Annotations["com.nvidia.binary.path"] != name || len(manifest.Layers) != 1 {
			t.Fatalf("%s: invalid CLI manifest: %+v", platform, manifest)
		}
		delete(manifest.Annotations, "com.nvidia.binary.path")
		if !maps.Equal(index.Annotations, manifest.Annotations) {
			t.Errorf("%s: release metadata not preserved on child", platform)
		}
		archiveName := "nodewright_" + version + "_" + strings.ReplaceAll(platform, "/", "_") + ".tar.gz"
		desc := manifest.Layers[0]
		layer := readFile(t, filepath.Join(first, desc.Digest))
		if desc.MediaType != "application/vnd.oci.image.layer.v1.tar+gzip" || desc.Annotations["org.opencontainers.image.title"] != archiveName ||
			!bytes.Equal(layer, readFile(t, filepath.Join(repo, "dist", archiveName))) {
			t.Fatalf("%s: layer differs from release archive %s", platform, archiveName)
		}
		if manifest.Config.MediaType != "application/vnd.oci.image.config.v1+json" {
			t.Errorf("unexpected config: %+v", manifest.Config)
		}
		config := readFile(t, filepath.Join(first, manifest.Config.Digest))
		zipped, err := gzip.NewReader(bytes.NewReader(layer))
		if err != nil {
			t.Fatalf("%s: layer is not gzip: %v", platform, err)
		}
		uncompressed, err := io.ReadAll(zipped)
		if err != nil {
			t.Fatalf("%s: decompress layer: %v", platform, err)
		}
		archive := tar.NewReader(bytes.NewReader(uncompressed))
		var entries []*tar.Header
		for {
			header, err := archive.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: read layer tar: %v", platform, err)
			}
			entries = append(entries, header)
		}
		if len(entries) != 1 {
			t.Fatalf("%s: layer holds %d entries, want only the binary", platform, len(entries))
		}
		entry := entries[0]
		if entry.Name != name || entry.Typeflag != tar.TypeReg {
			t.Errorf("%s: layer entry is %q (type %c), want the regular file %q", platform, entry.Name, entry.Typeflag, name)
		}
		if entry.Mode&0o7777 != 0o755 {
			t.Errorf("%s: layer entry mode = %o, want 755; extracting it must give a runnable plugin", platform, entry.Mode&0o7777)
		}
		if entry.Uid != 0 || entry.Gid != 0 || entry.Uname != "" || entry.Gname != "" {
			t.Errorf("%s: layer entry owned by %d:%d (%q:%q), want 0:0 with no names", platform, entry.Uid, entry.Gid, entry.Uname, entry.Gname)
		}
		if !entry.ModTime.Equal(cliCommitTime) {
			t.Errorf("%s: layer entry mtime = %v, want the commit time %v", platform, entry.ModTime, cliCommitTime)
		}

		var image struct {
			Architecture string                     `json:"architecture"`
			OS           string                     `json:"os"`
			Created      string                     `json:"created"`
			Config       map[string]json.RawMessage `json:"config"`
			History      []struct {
				Created    string `json:"created"`
				CreatedBy  string `json:"created_by"`
				EmptyLayer bool   `json:"empty_layer"`
			} `json:"history"`
			RootFS struct {
				Type    string   `json:"type"`
				DiffIDs []string `json:"diff_ids"`
			} `json:"rootfs"`
		}
		if err := json.Unmarshal(config, &image); err != nil {
			t.Fatalf("%s: config is not JSON: %v", platform, err)
		}
		if got := image.OS + "/" + image.Architecture; got != platform {
			t.Errorf("%s: config platform = %s, disagrees with index", platform, got)
		}
		if image.Created != stamp {
			t.Errorf("%s: config created = %q, want the commit time %q", platform, image.Created, stamp)
		}
		if image.Config == nil || len(image.Config) != 0 {
			t.Errorf("%s: expected an explicit empty runtime config, got %s", platform, config)
		}
		if len(image.History) != 1 || image.History[0].EmptyLayer || image.History[0].Created != stamp || image.History[0].CreatedBy == "" {
			t.Errorf("%s: expected one history entry for the archive at commit time, got %+v", platform, image.History)
		}
		if image.RootFS.Type != "layers" || len(image.RootFS.DiffIDs) != 1 || image.RootFS.DiffIDs[0] != sha256Digest(uncompressed) {
			t.Errorf("%s: config rootfs = %+v, want type layers with the one diff_id %s; scanners verify layers against it",
				platform, image.RootFS, sha256Digest(uncompressed))
		}
	}
	if len(remaining) > 0 {
		t.Errorf("missing CLI platforms: %v", remaining)
	}
}

// linkGNUTar puts GNU tar on the fake PATH as tar. The recipe uses GNU-only flags
// (--mtime, --mode) that the Ubuntu runner's tar has and bsdtar, macOS's
// tar, does not; Homebrew installs GNU tar as gtar.
func linkGNUTar(t *testing.T, bin string) {
	t.Helper()
	for _, candidate := range []string{"tar", "gtar"} {
		path, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		version, err := exec.Command(path, "--version").Output()
		if err != nil || !strings.Contains(string(version), "GNU tar") {
			continue
		}
		if err := os.Symlink(path, filepath.Join(bin, "tar")); err != nil {
			t.Fatalf("link GNU tar: %v", err)
		}
		return
	}
	t.Skip("GNU tar not found; the push step uses flags only GNU tar has")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return content
}

// Capture exactly the files handed to oras, keyed by their digest.
const fakeRecordingOras = `#!/usr/bin/env bash
set -euo pipefail
[[ "$2" == push ]]
shift 2
if [[ "$1" == --descriptor ]]; then
  shift
  [[ "$1" == --media-type && "$3" == ghcr.io/nvidia/nodewright/cli ]]
  digest="sha256:$(sha256sum "$4" | cut -d' ' -f1)"
  cp "$4" "$RUNNER_TEMP/$digest"
  jq -n --arg mediaType "$2" --arg digest "$digest" --argjson size "$(wc -c < "$4")" \
    '{mediaType: $mediaType, digest: $digest, size: $size}'
else
  [[ "$3" == "ghcr.io/nvidia/nodewright/cli:$VERSION" ]]
  cp "$4" "$RUNNER_TEMP/published.json"
fi
`
