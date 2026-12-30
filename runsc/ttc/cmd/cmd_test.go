// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"text/template"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/ttcremote"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
	ttcconsole "gvisor.dev/gvisor/runsc/ttc/console"
	ttcimages "gvisor.dev/gvisor/runsc/ttc/images"
	"gvisor.dev/gvisor/runsc/ttc/protocol"
	ttcstorage "gvisor.dev/gvisor/runsc/ttc/storage"
)

func TestRemoteExecSessionRoundTrip(t *testing.T) {
	runningExit := uint32(17)
	exitedStatus := uint32(7 << 8)
	created := time.Unix(123, 456).UTC()
	source := []boot.ExecSessionInfo{{
		ID: "build", ContainerID: "source-runtime", PID: 42, ConsoleID: "console-build",
		Terminal: true, State: boot.ExecSessionRunning, CreatedAt: created, ExitStatus: &runningExit,
	}, {
		ID: "finished", ContainerID: "source-runtime", PID: 43, ConsoleID: "console-finished",
		State: boot.ExecSessionExited, CreatedAt: created.Add(time.Second), ExitStatus: &exitedStatus,
	}}
	transport := remoteExecSessions(source)
	if len(transport) != 2 || transport[0].ID != "build" || transport[1].ID != "finished" {
		t.Fatalf("transport sessions=%+v", transport)
	}
	restored := bootExecSessions(transport, "target-runtime")
	if len(restored) != 2 {
		t.Fatalf("restored sessions=%+v", restored)
	}
	got := restored[0]
	if got.ID != "build" || got.ContainerID != "target-runtime" || got.PID != 42 || got.ConsoleID != "console-build" || !got.Terminal || got.State != boot.ExecSessionRunning || !got.CreatedAt.Equal(created) || got.ExitStatus == nil || *got.ExitStatus != runningExit {
		t.Fatalf("restored session=%+v", got)
	}
	finished := restored[1]
	if finished.ID != "finished" || finished.ContainerID != "target-runtime" || finished.State != boot.ExecSessionExited || finished.ExitStatus == nil || *finished.ExitStatus != exitedStatus {
		t.Fatalf("restored exited session=%+v", finished)
	}
	*source[0].ExitStatus = 99
	if *transport[0].ExitStatus != 17 || *restored[0].ExitStatus != 17 {
		t.Fatal("exec-session exit status aliases source storage")
	}
}

func TestBranchRemovalRequiresForce(t *testing.T) {
	if !branchRemovalRequiresForce("running", false) || !branchRemovalRequiresForce("paused", false) {
		t.Fatal("live healthy branch did not require forced removal")
	}
	if branchRemovalRequiresForce("exited", false) {
		t.Fatal("exited branch required forced removal")
	}
	if branchRemovalRequiresForce("running", true) {
		t.Fatal("fenced corrupted branch retained stale force requirement")
	}
}

func TestDistributedConsoleLogRelay(t *testing.T) {
	dir := t.TempDir()
	older := filepath.Join(dir, "older.log")
	newer := filepath.Join(dir, "newer.log")
	if err := os.WriteFile(older, []byte("older\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newer, []byte("newer\n"), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := newDistributedPageRelay(listener, nil, "", "")
	defer relay.Close()
	var token [16]byte
	copy(token[:], "console-log-test")
	openExtent := func(path string) remoteConsoleLogExtent {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			t.Fatal(err)
		}
		return remoteConsoleLogExtent{file: file, size: info.Size()}
	}
	if err := relay.ConfigureConsoleLogs(token, map[string][]remoteConsoleLogExtent{"build": {openExtent(older), openExtent(newer)}}); err != nil {
		t.Fatal(err)
	}
	// A running session may append after capture. The relay must expose exactly
	// the captured prefix, not the file's later length.
	file, err := os.OpenFile(newer, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("late\n"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "target", "build.log")
	if err := fetchRemoteConsoleLog(t.Context(), listener.Addr().String(), token, "build", uint64(len("older\nnewer\n")), destination); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if want := "older\nnewer\n"; string(got) != want {
		t.Fatalf("retained output=%q, want %q", got, want)
	}
	// Installation is idempotent after a lost Prepare response.
	if err := fetchRemoteConsoleLog(t.Context(), listener.Addr().String(), token, "build", uint64(len(got)), destination); err != nil {
		t.Fatalf("idempotent fetch: %v", err)
	}
	got, err = os.ReadFile(destination)
	if err != nil || string(got) != "older\nnewer\n" {
		t.Fatalf("idempotent retained output=%q, err=%v", got, err)
	}
	// Returning to a node can find an older disjoint segment of the same
	// session. It precedes the current source segment and must not be replaced.
	disjoint := filepath.Join(dir, "target", "disjoint.log")
	if err := os.WriteFile(disjoint, []byte("previous\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fetchRemoteConsoleLog(t.Context(), listener.Addr().String(), token, "build", uint64(len("older\nnewer\n")), disjoint); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(disjoint); err != nil || string(got) != "previous\nolder\nnewer\n" {
		t.Fatalf("merged retained output=%q, err=%v", got, err)
	}
	// An existing prefix is already included by the source and must not be
	// duplicated.
	prefix := filepath.Join(dir, "target", "prefix.log")
	if err := os.WriteFile(prefix, []byte("older\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fetchRemoteConsoleLog(t.Context(), listener.Addr().String(), token, "build", uint64(len("older\nnewer\n")), prefix); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(prefix); err != nil || string(got) != "older\nnewer\n" {
		t.Fatalf("prefix retained output=%q, err=%v", got, err)
	}
}

func TestDistributedArtifactRelay(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := newDistributedPageRelay(listener, nil, "", "")
	defer relay.Close()
	var token [16]byte
	copy(token[:], "artifact-test")
	payload := bytes.Repeat([]byte("kernel-state\n"), 1<<12)
	if err := relay.ConfigureArtifacts(token, map[string][]byte{"metadata": payload}); err != nil {
		t.Fatal(err)
	}
	file, err := fetchRemoteArtifact(t.Context(), listener.Addr().String(), token, "metadata", uint64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(file)
	file.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("artifact bytes=%d, want %d, err=%v", len(got), len(payload), err)
	}
	if _, err := fetchRemoteArtifact(t.Context(), listener.Addr().String(), token, "metadata", uint64(len(payload))+1); err == nil {
		t.Fatal("accepted mismatched artifact size")
	}
	wrong := token
	wrong[0]++
	if _, err := fetchRemoteArtifact(t.Context(), listener.Addr().String(), wrong, "metadata", uint64(len(payload))); err == nil {
		t.Fatal("accepted wrong artifact token")
	}
}

func TestApplyColdFilesystemRestoreIDs(t *testing.T) {
	roots := []cluster.FilesystemRootDescriptor{
		{Source: "/run/ttc/rootfs-upper", RepositoryID: "cache-rootfs", RestoreID: "cache-rootfs"},
		{Source: "/run/ttc/volume-data", RepositoryID: "cache-data", RestoreID: "cache-data"},
	}
	cold := []coldFilesystemSnapshot{
		{Root: cluster.FilesystemRootDescriptor{Source: "/run/ttc/volume-data", RestoreID: "captured-data"}},
		{Root: cluster.FilesystemRootDescriptor{Source: "/run/ttc/rootfs-upper", RestoreID: "captured-rootfs"}},
	}
	if err := applyColdFilesystemRestoreIDs(roots, cold); err != nil {
		t.Fatal(err)
	}
	if got, want := roots[0].RestoreID, "captured-rootfs"; got != want {
		t.Fatalf("rootfs restore ID=%q, want %q", got, want)
	}
	if got, want := roots[1].RestoreID, "captured-data"; got != want {
		t.Fatalf("data restore ID=%q, want %q", got, want)
	}
	if err := applyColdFilesystemRestoreIDs(roots[:1], cold); err == nil || !strings.Contains(err.Error(), "unmatched") {
		t.Fatalf("unmatched cold filesystem error=%v", err)
	}
	duplicate := append(append([]coldFilesystemSnapshot(nil), cold...), cold[0])
	if err := applyColdFilesystemRestoreIDs(roots, duplicate); err == nil || !strings.Contains(err.Error(), "repeats") {
		t.Fatalf("duplicate cold filesystem error=%v", err)
	}
}

func TestApplyDehydratedFilesystemRestoreIDsAllowsPendingPublication(t *testing.T) {
	roots := []cluster.FilesystemRootDescriptor{{
		Source: "/run/ttc/rootfs-upper", RepositoryID: "local-rootfs", RestoreID: "local-rootfs",
	}}
	if err := applyDehydratedFilesystemRestoreIDs(roots, "", 8); err != nil {
		t.Fatal(err)
	}
	if got, want := roots[0].RestoreID, "local-rootfs"; got != want {
		t.Fatalf("pending-publication restore ID=%q, want %q", got, want)
	}
	// A branch dehydrated again names its earlier publication's manifest,
	// of another capture, until its own publication commits.
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	data, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: "web", Branch: "main", PublicationID: "publication-earlier", Kind: "dehydrate",
		MemorySnapshot: 5, ControlRoot: ttcsnapshot.ObjectID{Snapshot: 5, Ordinal: 2, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
		Filesystems: []coldFilesystemSnapshot{{Root: cluster.FilesystemRootDescriptor{
			Source: "/run/ttc/rootfs-upper", RepositoryID: "0123456789abcdef0123456789abcdef", RestoreID: "earlier-rootfs",
			BranchID: "main", Root: ttcsnapshot.ObjectID{Snapshot: 5, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(), NextInode: 2,
		}, Origins: []uint64{5}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := applyDehydratedFilesystemRestoreIDs(roots, manifestPath, 8); err != nil {
		t.Fatal(err)
	}
	if got, want := roots[0].RestoreID, "local-rootfs"; got != want {
		t.Fatalf("restore ID beside an earlier publication's manifest=%q, want %q", got, want)
	}
	// The manifest of the capture itself names its identities.
	if err := applyDehydratedFilesystemRestoreIDs(roots, manifestPath, 5); err != nil {
		t.Fatal(err)
	}
	if got, want := roots[0].RestoreID, "earlier-rootfs"; got != want {
		t.Fatalf("restore ID from the capture's own manifest=%q, want %q", got, want)
	}
}

// A restore of a dehydration capture, a dehydrated fork's child copying its
// source's, maps this node's repositories to the identities the capture saved
// its filesystems under, which the capture's publication recorded. The
// node's repository map names one identity per repository, of the latest
// restore here, which other restores rewrite: a child restored after its
// source was materialized here found another restore's, and its filesystem
// "was not provided". A capture made since its publication was made here, of
// the repositories as the map has them.
func TestDehydrationRestoreIDsAreTheCapturePublications(t *testing.T) {
	dataRoot := t.TempDir()
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repository, err := manager.Create("family")
	if err != nil {
		t.Fatal(err)
	}
	current, path := repository.Info().ID, repository.Path()
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	containerDir := filepath.Join(dataRoot, "containers", "family")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	const otherRestore = "fedcba9876543210fedcba9876543210"
	repositories := fmt.Sprintf(`[{"source":"/upper","path":%q,"branch":"main","copy_mode":"full-copy","private":true,"restore_id":%q}]`, path, otherRestore)
	config, err := json.Marshal(map[string]any{"annotations": map[string]string{specutils.AnnotationTTCVolumeRepositories: repositories}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "family", Name: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "source", State: "dehydrated", StorageState: "shared"}},
	}); err != nil {
		t.Fatal(err)
	}
	const captured = "0123456789abcdef0123456789abcdef"
	root := ttcsnapshot.ObjectID{Snapshot: 3, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	manifest := coldBranchManifest{
		Version: 5, Container: "family", Branch: "source", PublicationID: "publication-source", Kind: "dehydrate",
		MemorySnapshot: 8, ControlRoot: ttcsnapshot.ObjectID{Snapshot: 8, Ordinal: 2, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
		Filesystems: []coldFilesystemSnapshot{{Root: cluster.FilesystemRootDescriptor{
			Source: "/upper", RepositoryID: captured, RestoreID: captured,
			BranchID: "main", Root: root.String(), NextInode: 2,
		}, Origins: []uint64{3}}},
	}
	manifestPath := filepath.Join(dataRoot, "cold", "manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{dataRoot: dataRoot}
	info, err := b.containerStore().LoadContainer("family")
	if err != nil {
		t.Fatal(err)
	}
	source := ttcbundle.BranchInfo{ID: "source", StorageManifest: manifestPath, SnapshotID: 8}
	ids, err := b.dehydrationRestoreIDs(info, source)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids[current]; got != captured {
		t.Fatalf("a published capture restores repository %s as %q, want its publication's %q", current, got, captured)
	}
	source.SnapshotID = 9
	if ids, err = b.dehydrationRestoreIDs(info, source); err != nil {
		t.Fatal(err)
	}
	if got := ids[current]; got != otherRestore {
		t.Fatalf("a capture made since its publication restores repository %s as %q, want the map's %q", current, got, otherRestore)
	}
}

func writeCurrentBundleFixture(path string, input ttcbundle.ContainerInfo) error {
	info := input
	info.Branches = append([]ttcbundle.BranchInfo(nil), input.Branches...)
	if info.ID == "" {
		info.ID = filepath.Base(filepath.Dir(path))
	}
	if info.State == "" {
		info.State = "created"
	}
	if len(info.Branches) == 0 {
		info.Branches = []ttcbundle.BranchInfo{{ID: "main", CreatedAt: info.CreatedAt}}
	}
	for i := range info.Branches {
		branch := &info.Branches[i]
		if branch.FilesystemBranch == "" {
			branch.FilesystemBranch = branch.ID
		}
		if branch.State == "" {
			branch.State = info.State
		}
		if branch.StorageState == "" {
			branch.StorageState = "local"
		}
	}
	if !info.LiveForkEligible && info.LiveForkWaiver == "" {
		info.LiveForkEligible = true
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		return err
	}
	// Production metadata writers replace container.json atomically. Tests that
	// exercise publication/read ordering must preserve that contract; truncating
	// the file in place creates a partial-JSON race that cannot occur in TTC.
	temp, err := os.CreateTemp(filepath.Dir(path), ".container.json.fixture-")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(encoded); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}

func TestLogicalFamilyID(t *testing.T) {
	for _, tc := range []struct {
		name string
		info ttcbundle.ContainerInfo
		want string
	}{
		{name: "local physical identity", info: ttcbundle.ContainerInfo{ID: "physical"}, want: "physical"},
		{name: "migrated logical identity", info: ttcbundle.ContainerInfo{ID: "physical", DistributedFamilyID: "family"}, want: "family"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := logicalFamilyID(tc.info); got != tc.want {
				t.Fatalf("logicalFamilyID(%+v) = %q, want %q", tc.info, got, tc.want)
			}
		})
	}
}

func TestPortIngressPersistencePolicy(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		backend *runtimeBackend
		want    bool
	}{
		{name: "no manager", backend: &runtimeBackend{}},
		{name: "standalone manager", backend: &runtimeBackend{portIngress: newPortIngressManager(&daemonServer{})}},
		{name: "cluster manager", backend: &runtimeBackend{portIngress: newPortIngressManager(&daemonServer{clusterPlacements: placements})}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.backend.usesEphemeralPortIngress(); got != tc.want {
				t.Fatalf("usesEphemeralPortIngress()=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestDistributedPortIngressUsesPlacementCatalogWithoutLocalBundle(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "web", BranchID: "main",
		PhysicalContainer: "physical", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hostPort := uint16(probe.Addr().(*net.TCPAddr).Port)
	probe.Close()
	server := &daemonServer{clusterPlacements: placements}
	manager := newPortIngressManager(server)
	server.portIngress = manager
	defer manager.Close()
	binding := ttcbundle.PortBinding{HostIP: "127.0.0.1", HostPort: hostPort, ContainerPort: 8080, Protocol: "tcp"}
	if err := manager.Publish(selector{container: "web", branch: "main"}, binding); err != nil {
		t.Fatal(err)
	}
	listed, err := manager.List("web")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].HostPort != hostPort {
		t.Fatalf("listed bindings=%+v", listed)
	}
	if err := manager.Unpublish(selector{container: "web", branch: "main"}, binding); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedPortIngressRejectsKnownNonTTCNetwork(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "family")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "family", Name: "web", BundleDir: bundleDir, NetworkMode: "none",
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "web", BranchID: "main",
		PhysicalContainer: "family", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{dataRoot: root, clusterPlacements: placements}
	manager := newPortIngressManager(server)
	server.portIngress = manager
	defer manager.Close()
	err = manager.Publish(selector{container: "web", branch: "main"}, ttcbundle.PortBinding{
		HostIP: "127.0.0.1", HostPort: 1, ContainerPort: 8080, Protocol: "tcp",
	})
	if err == nil || !strings.Contains(err.Error(), `network mode "none", not ttc`) {
		t.Fatalf("Publish() error=%v, want network-mode rejection", err)
	}
}

func TestDistributedPortIngressCanPrecedeInitialPlacement(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hostPort := uint16(probe.Addr().(*net.TCPAddr).Port)
	probe.Close()
	server := &daemonServer{clusterPlacements: placements}
	manager := newPortIngressManager(server)
	server.portIngress = manager
	defer manager.Close()
	info := ttcbundle.ContainerInfo{
		ID: "family", Name: "web", NetworkMode: "ttc",
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "creating"}},
	}
	binding := ttcbundle.PortBinding{HostIP: "127.0.0.1", HostPort: hostPort, ContainerPort: 8080, Protocol: "tcp"}
	if err := manager.PublishPrepared(info, "main", binding); err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "web", BranchID: "main",
		PhysicalContainer: "family", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: "boot-a", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	listed, err := manager.List("family")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].HostPort != hostPort {
		t.Fatalf("listed pre-placement bindings=%+v", listed)
	}
	if err := manager.Unpublish(selector{container: "family", branch: "main"}, binding); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRunIngressKeepsListenerAtEntryDaemon(t *testing.T) {
	args := []string{"run", "-dit", "--node", "node-b", "--name", "web", "--network=ttc", "-p", "127.0.0.1:18080:8080", "--publish=18081:8081", "image", "serve", "-p", "guest-argument"}
	clean, prepared, err := prepareRunIngress(args)
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil || prepared.target != (selector{container: "web", branch: "main"}) {
		t.Fatalf("prepared=%+v", prepared)
	}
	if len(prepared.bindings) != 2 || prepared.bindings[0].HostPort != 18080 || prepared.bindings[1].HostPort != 18081 {
		t.Fatalf("bindings=%+v", prepared.bindings)
	}
	want := []string{"run", "-dit", "--node", "node-b", "--name", "web", "--network=ttc", "image", "serve", "-p", "guest-argument"}
	if !slices.Equal(clean, want) {
		t.Fatalf("clean=%q, want %q", clean, want)
	}
}

func TestPrepareRunIngressMakesGeneratedNameExplicit(t *testing.T) {
	clean, prepared, err := prepareRunIngress([]string{"run", "-d", "--network=ttc", "-p=18080:80", "image"})
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil || !strings.HasPrefix(prepared.target.container, "ttc-") {
		t.Fatalf("prepared=%+v", prepared)
	}
	if len(clean) < 4 || clean[1] != "--name" || clean[2] != prepared.target.container {
		t.Fatalf("clean=%q does not expose generated name %q", clean, prepared.target.container)
	}
}

func TestPrepareRunIngressRejectsNonTTCNetwork(t *testing.T) {
	if _, _, err := prepareRunIngress([]string{"run", "-d", "-p", "18080:80", "image"}); err == nil || !strings.Contains(err.Error(), "--network=ttc") {
		t.Fatalf("prepareRunIngress() error=%v, want network rejection", err)
	}
}

func TestDaemonStatusWriterObservesSplitFrames(t *testing.T) {
	var framed bytes.Buffer
	var mu sync.Mutex
	if err := writeDaemonFrame(&framed, &mu, daemonFrameStdout, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := writeDaemonStatus(&framed, &mu, 7); err != nil {
		t.Fatal(err)
	}
	var forwarded bytes.Buffer
	observer := &daemonStatusWriter{writer: &forwarded}
	data := framed.Bytes()
	for len(data) != 0 {
		n := min(3, len(data))
		if _, err := observer.Write(data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	if !bytes.Equal(forwarded.Bytes(), framed.Bytes()) {
		t.Fatal("observer changed the daemon frame stream")
	}
	if !observer.statusSeen || observer.status != 7 {
		t.Fatalf("statusSeen=%t status=%d", observer.statusSeen, observer.status)
	}
}

func TestDistributedPageRelayAcceptsPastIdleFilesystemStream(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := newDistributedPageRelay(listener, nil, "source", "session")
	defer relay.Close()
	idle, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	active, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if _, err := active.Write([]byte("TTCF")); err != nil {
		t.Fatal(err)
	}
	if err := active.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := active.Read(one[:]); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("second stream was not classified while first stayed idle: %v", err)
	}
}

func TestDockerCompatibleHelpIsLocalAndSuccessful(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "ttcd.sock")
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"flag command", []string{"run", "--help"}, "Usage of run:"},
		{"container namespace", []string{"container", "--help"}, "Usage: ttc container COMMAND"},
		{"container subcommand", []string{"container", "run", "--help"}, "Usage of run:"},
		{"pause", []string{"pause", "--help"}, "Usage: ttc pause"},
		{"unpause", []string{"unpause", "--help"}, "Usage: ttc unpause"},
		{"top", []string{"top", "--help"}, "Usage: ttc top"},
		{"cp", []string{"cp", "--help"}, "Usage: ttc cp"},
		{"events", []string{"events", "--help"}, "Usage: ttc events"},
		{"image inspect", []string{"image", "inspect", "--help"}, "Usage: ttc image inspect"},
		{"image load", []string{"image", "load", "--help"}, "Usage: ttc image load"},
		{"image save", []string{"image", "save", "--help"}, "Usage: ttc image save"},
		{"commit", []string{"commit", "--help"}, "Usage: ttc commit"},
		{"exec wait", []string{"exec", "wait", "--help"}, "Usage: ttc exec wait"},
		{"daemon", []string{"daemon", "--help"}, "Usage: ttc daemon"},
		{"volume", []string{"volume", "--help"}, "Usage: ttc volume"},
		{"volume create", []string{"volume", "create", "--help"}, "Usage: ttc volume create"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := append([]string{"--daemon-socket", socket}, test.args...)
			if status := Run(args, strings.NewReader(""), &stdout, &stderr); status != 0 {
				t.Fatalf("status=%d, stdout=%q, stderr=%q", status, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), test.want) {
				t.Fatalf("stdout=%q, want %q", stdout.String(), test.want)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr=%q", stderr.String())
			}
			if _, err := os.Stat(socket); !os.IsNotExist(err) {
				t.Fatalf("help created daemon socket: %v", err)
			}
		})
	}
}

func TestPortLockHolderUsesRecordedPID(t *testing.T) {
	const (
		container = "port-owner-test"
		branch    = "child"
		endpoint  = "127.0.0.1:32123:8080"
	)
	lockPath := filepath.Join(t.TempDir(), "port.lock")
	command := exec.Command(os.Args[0], "-test.run=^TestPortLockHolderHelper$", "--", "port-forward", "--branch="+branch, container, endpoint)
	command.Env = append(os.Environ(), "TTC_PORT_LOCK_HELPER="+lockPath)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	ready := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(stdout, ready); err != nil {
		t.Fatalf("waiting for helper: %v", err)
	}
	if string(ready) != "ready\n" {
		t.Fatalf("helper readiness = %q", ready)
	}

	pid, err := portLockHolder(lockPath, container, branch, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if pid != command.Process.Pid {
		t.Fatalf("portLockHolder returned PID %d, want %d", pid, command.Process.Pid)
	}
}

func TestPortLockHolderHelper(t *testing.T) {
	lockPath := os.Getenv("TTC_PORT_LOCK_HELPER")
	if lockPath == "" {
		return
	}
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := recordPortSidecarPID(lockFile, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

func TestQuarantineCommandsAddressBranchState(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"quarantine", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("quarantine status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := b.quarantineTarget, (selector{container: "web", branch: "child"}); got != want || !b.quarantineEnabled {
		t.Fatalf("quarantine call=(%v, %t), want (%v, true)", got, b.quarantineEnabled, want)
	}
	if got, want := stdout.String(), "web@child\n"; got != want {
		t.Fatalf("quarantine output=%q, want %q", got, want)
	}

	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"unquarantine", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("unquarantine status=%d, stderr=%q", status, stderr.String())
	}
	if b.quarantineTarget != (selector{container: "web", branch: "child"}) || b.quarantineEnabled {
		t.Fatalf("unquarantine call=(%v, %t)", b.quarantineTarget, b.quarantineEnabled)
	}
}

func TestMigrateCommand(t *testing.T) {
	backend := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"migrate", "--node", "node-b", "web@main"}, &stdout, &stderr, backend); status != 0 {
		t.Fatalf("status=%d stderr=%q", status, stderr.String())
	}
	if backend.migrateTarget.String() != "web@main" || backend.migrateNode != "node-b" || stdout.String() != "web@main\n" {
		t.Fatalf("migration=(%s, %q) stdout=%q", backend.migrateTarget, backend.migrateNode, stdout.String())
	}
}

func TestTTYStatRoutesNamedSessionAndJSON(t *testing.T) {
	backend := &fakeBackend{ttyObservation: kernel.InternalConsoleObservation{
		Version: 1, InputPendingBytes: 7, Canonical: true, ForegroundPGID: 42,
	}}
	var stdout bytes.Buffer
	if err := runTTY([]string{"stat", "demo@main", "--session", "build1", "--json"}, &stdout, backend); err != nil {
		t.Fatal(err)
	}
	if backend.ttyTarget != (selector{container: "demo", branch: "main"}) || backend.ttySession != "build1" {
		t.Fatalf("tty route target=%v session=%q", backend.ttyTarget, backend.ttySession)
	}
	var got kernel.InternalConsoleObservation
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.InputPendingBytes != 7 || !got.Canonical || got.ForegroundPGID != 42 {
		t.Fatalf("tty observation=%+v", got)
	}
}

func TestTTYStatHumanOutputIncludesCausalFields(t *testing.T) {
	backend := &fakeBackend{ttyObservation: kernel.InternalConsoleObservation{
		Version: 1, SessionEpoch: 9, InputConsumedBytes: 17,
		TermiosGeneration: 2, ForegroundPGIDGeneration: 3,
		InputFlushGeneration: 4, ReplicaOpenCount: 5,
	}}
	var stdout bytes.Buffer
	if err := runTTY([]string{"stat", "demo@main", "--session", "build1"}, &stdout, backend); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"session_epoch=9", "input_consumed=17", "termios_generation=2",
		"foreground_generation=3", "input_flush_generation=4", "replica_open_count=5",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("human observation %q does not contain %q", stdout.String(), want)
		}
	}
}

func TestStatsJSONIncludesFamilyTotals(t *testing.T) {
	backend := &fakeBackend{resourceStatsResult: FamilyResourceStats{
		Container: "demo", ResidentMemoryUniqueBytes: 4096, FilesystemUniqueBytes: 8192,
		ImageCacheBytes: 16384, ImageCacheTotalBytes: 32768,
		SnapshotGraph: &SnapshotGraphResourceStats{Sequence: 7, Objects: 11, FamilyReachableObjects: 5, PendingReferenceOperations: 1},
		Branches: []BranchResourceStats{{
			Target: "demo@main", State: "running", NodeID: "node-a", Quarantined: true,
			SnapshotID: 3, MemoryRoots: []string{"memory/root"}, MemoryRootObjects: []string{"object-3"}, FilesystemRoot: "filesystem-root",
			ResidentMemory: ResourceBytes{PrivateBytes: 4096, TotalBytes: 4096},
		}},
	}}
	var stdout bytes.Buffer
	if err := runStats([]string{"--json", "--no-stream", "demo@main"}, &stdout, io.Discard, backend); err != nil {
		t.Fatal(err)
	}
	if backend.resourceStatsTarget != (selector{container: "demo", branch: "main"}) {
		t.Fatalf("stats target=%v", backend.resourceStatsTarget)
	}
	var got FamilyResourceStats
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ResidentMemoryUniqueBytes != 4096 || got.FilesystemUniqueBytes != 8192 || got.ImageCacheBytes != 16384 || got.ImageCacheTotalBytes != 32768 || len(got.Branches) != 1 ||
		got.SnapshotGraph == nil || got.SnapshotGraph.Sequence != 7 || got.SnapshotGraph.FamilyReachableObjects != 5 || got.Branches[0].SnapshotID != 3 || got.Branches[0].NodeID != "node-a" || !got.Branches[0].Quarantined || got.Branches[0].FilesystemRoot != "filesystem-root" {
		t.Fatalf("stats=%+v", got)
	}
}

func TestStatsHumanOutputUsesPrintablePadding(t *testing.T) {
	stats := FamilyResourceStats{Container: "demo", Branches: []BranchResourceStats{{
		Target: "demo@main", State: "running", StorageState: "local",
	}}}
	var stdout bytes.Buffer
	if err := writeResourceStats(&stdout, stats, false); err != nil {
		t.Fatal(err)
	}
	for _, b := range stdout.Bytes() {
		if b < 0x20 && b != '\n' && b != '\t' {
			t.Fatalf("human stats contains control byte %#x: %q", b, stdout.String())
		}
	}
	if !strings.Contains(stdout.String(), "demo@main") {
		t.Fatalf("human stats=%q", stdout.String())
	}
}

func TestStatsHumanOutputShowsHugePages(t *testing.T) {
	stats := FamilyResourceStats{Container: "demo", ApplicationMappedBytes: 400_000_000, ApplicationHugePageBytes: 300_000_000}
	var stdout bytes.Buffer
	if err := writeResourceStats(&stdout, stats, false); err != nil {
		t.Fatal(err)
	}
	if want := "application memory in huge pages: 300MB of 400MB (75%)\n"; !strings.HasSuffix(stdout.String(), want) {
		t.Fatalf("human stats=%q, want it to end %q", stdout.String(), want)
	}
	stdout.Reset()
	stats.ApplicationMappedBytes, stats.ApplicationHugePageBytes = 0, 0
	if err := writeResourceStats(&stdout, stats, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String(), "huge pages") {
		t.Fatalf("human stats of a family running nowhere here=%q", stdout.String())
	}
}

func TestSmapsRollupOfThisProcess(t *testing.T) {
	rss, huge, err := smapsRollup(os.Getpid())
	if err != nil {
		t.Skipf("no smaps_rollup: %v", err)
	}
	if rss == 0 || huge > rss {
		t.Fatalf("rss=%d huge=%d", rss, huge)
	}
	if children := processChildren(); !slices.Contains(children[os.Getppid()], os.Getpid()) {
		t.Fatalf("this process is not among its parent's children: %v", children[os.Getppid()])
	}
	if children := processChildrenOf(os.Getppid()); !slices.Contains(children, os.Getpid()) {
		t.Fatalf("this process is not among its parent's children: %v", children)
	}
}

// TestProcessChildrenOfEveryThread checks that the children a process's
// threads started are each its children, as the stub processes of a Sentry's
// threads are, and that the scan of the host's processes finds the same.
func TestProcessChildrenOfEveryThread(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the host's processes are read from /proc")
	}
	var started []int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each on a thread of its own, which exits with it.
			runtime.LockOSThread()
			child := exec.Command("sleep", "30")
			if err := child.Start(); err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			started = append(started, child.Process.Pid)
			mu.Unlock()
			t.Cleanup(func() {
				_ = child.Process.Kill()
				_ = child.Wait()
			})
		}()
	}
	wg.Wait()
	slices.Sort(started)
	children := processChildrenOf(os.Getpid())
	for _, pid := range started {
		if !slices.Contains(children, pid) {
			t.Fatalf("children %v lack %d of %v", children, pid, started)
		}
	}
	scanned := processChildren()[os.Getpid()]
	slices.Sort(scanned)
	if !slices.Equal(children, scanned) {
		t.Fatalf("children %v, scanned %v", children, scanned)
	}
}

// startOnThreadOfItsOwn starts sleep from a thread of its own, other than the
// process's first, which the Go runtime ends once exit is closed. It returns
// the child's PID and the thread's ID.
func startOnThreadOfItsOwn(t *testing.T) (child, tid int, exit chan struct{}) {
	t.Helper()
	type started struct {
		child, tid int
		err        error
	}
	for range 100 {
		end := make(chan struct{})
		ready := make(chan started, 1)
		go func() {
			runtime.LockOSThread()
			self, err := os.Readlink("/proc/thread-self")
			if err != nil {
				ready <- started{err: err}
				return
			}
			tid, err := strconv.Atoi(filepath.Base(self))
			if err != nil {
				ready <- started{err: err}
				return
			}
			if tid == os.Getpid() {
				// The runtime does not end the first thread: try another.
				runtime.UnlockOSThread()
				ready <- started{}
				return
			}
			sleep := exec.Command("sleep", "30")
			if err := sleep.Start(); err != nil {
				ready <- started{err: err}
				return
			}
			t.Cleanup(func() {
				_ = sleep.Process.Kill()
				_ = sleep.Wait()
			})
			ready <- started{child: sleep.Process.Pid, tid: tid}
			// The goroutine ends locked to the thread, which ends with it.
			<-end
		}()
		s := <-ready
		if s.err != nil {
			t.Fatal(s.err)
		}
		if s.tid != 0 {
			return s.child, s.tid, end
		}
	}
	t.Fatal("no goroutine ran on a thread other than the process's first")
	return 0, 0, nil
}

// TestProcessChildrenOfAThreadThatExits checks that the child of a thread that
// exits as processChildrenOf reads the threads, which then moves to the
// process's first thread, is listed once: whether the thread exits before its
// children are read, or after. Read first to last, the threads missed the
// child that moved to the first after it was read, and a stats left out the
// stub processes of a Sentry's exited threads.
func TestProcessChildrenOfAThreadThatExits(t *testing.T) {
	if runtime.GOOS != "linux" || !threadChildrenListed() {
		t.Skip("the children of each thread are read from /proc")
	}
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("before=%t", before), func(t *testing.T) {
			child, tid, exit := startOnThreadOfItsOwn(t)
			thread := filepath.Join("/proc", strconv.Itoa(os.Getpid()), "task", strconv.Itoa(tid), "children")
			read := readThreadChildren
			t.Cleanup(func() { readThreadChildren = read })
			exited := false
			exitThread := func() {
				exited = true
				close(exit)
				// The thread's children have moved once it is gone.
				deadline := time.Now().Add(10 * time.Second)
				for {
					if _, err := os.Stat(filepath.Dir(thread)); errors.Is(err, os.ErrNotExist) {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("thread %d did not exit", tid)
					}
					time.Sleep(time.Millisecond)
				}
			}
			readThreadChildren = func(path string) ([]byte, error) {
				if path == thread && before && !exited {
					exitThread()
				}
				listed, err := read(path)
				if path == thread && !before && !exited {
					exitThread()
				}
				return listed, err
			}
			children := processChildrenOf(os.Getpid())
			if !exited {
				t.Fatalf("the children of thread %d were not read", tid)
			}
			listed := 0
			for _, pid := range children {
				if pid == child {
					listed++
				}
			}
			if listed != 1 {
				t.Fatalf("children %v list %d %d times, want once", children, child, listed)
			}
		})
	}
}

func TestParseSelector(t *testing.T) {
	tests := []struct {
		input string
		want  selector
		err   bool
	}{
		{input: "web", err: true},
		{input: "web@test-a", want: selector{container: "web", branch: "test-a"}},
		{input: "", err: true},
		{input: "@child", err: true},
		{input: "web@", err: true},
		{input: "web@child@again", err: true},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			got, err := parseSelector(test.input)
			if (err != nil) != test.err {
				t.Fatalf("parseSelector(%q) error: %v, want error=%t", test.input, err, test.err)
			}
			if got != test.want {
				t.Errorf("parseSelector(%q) = %+v, want %+v", test.input, got, test.want)
			}
		})
	}
}

func TestParseSelectorOrMain(t *testing.T) {
	tests := []struct {
		input string
		want  selector
		err   bool
	}{
		{input: "web", want: selector{container: "web", branch: defaultBranchID}},
		{input: strings.Repeat("a", 64), want: selector{container: strings.Repeat("a", 64), branch: defaultBranchID}},
		{input: "web@child", want: selector{container: "web", branch: "child"}},
		{input: "", err: true},
		{input: "web@", err: true},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			got, err := parseSelectorOrMain(test.input)
			if (err != nil) != test.err {
				t.Fatalf("parseSelectorOrMain(%q) error: %v, want error=%t", test.input, err, test.err)
			}
			if got != test.want {
				t.Errorf("parseSelectorOrMain(%q) = %+v, want %+v", test.input, got, test.want)
			}
		})
	}
}

func TestPortCommandsAreBranchAware(t *testing.T) {
	b := &fakeBackend{portList: []ttcbundle.PortBinding{
		{HostIP: "127.0.0.1", HostPort: 8080, ContainerPort: 80, Protocol: "tcp", BranchID: "main"},
		{HostIP: "127.0.0.1", HostPort: 8081, ContainerPort: 80, Protocol: "tcp", BranchID: "child"},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"port", "publish", "web@child", "127.0.0.1:8082:8080"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("port publish status=%d, stderr=%q", status, stderr.String())
	}
	if b.publishedTarget != (selector{container: "web", branch: "child"}) || b.publishedBinding != (ttcbundle.PortBinding{HostIP: "127.0.0.1", HostPort: 8082, ContainerPort: 8080, Protocol: "tcp", BranchID: "child"}) {
		t.Errorf("publish=(%+v, %+v)", b.publishedTarget, b.publishedBinding)
	}
	stdout.Reset()
	if status := runCommand([]string{"port", "ls", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("port ls status=%d, stderr=%q", status, stderr.String())
	}
	if !strings.Contains(stdout.String(), "web@main") || strings.Contains(stdout.String(), "web@child") {
		t.Errorf("port ls output=%q", stdout.String())
	}
	stdout.Reset()
	if status := runCommand([]string{"port", "ls", "--json", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("port ls child status=%d, stderr=%q", status, stderr.String())
	}
	if strings.Contains(stdout.String(), `"branch_id": "main"`) || !strings.Contains(stdout.String(), `"branch_id": "child"`) {
		t.Errorf("filtered port JSON=%q", stdout.String())
	}
	stdout.Reset()
	if status := runCommand([]string{"port", "unpublish", "web@child", "127.0.0.1:8081:80/tcp"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("port unpublish status=%d, stderr=%q", status, stderr.String())
	}
	if b.unpublishedTarget != (selector{container: "web", branch: "child"}) || b.unpublishedBinding.Branch() != "child" || b.unpublishedBinding.HostPort != 8081 {
		t.Errorf("unpublish=(%+v, %+v)", b.unpublishedTarget, b.unpublishedBinding)
	}
}

// A port ls of a branch that no binding of its family names is refused if the
// branch does not exist, as every other command of one is, and lists nothing
// if it does; a binding of a branch is listed whether or not the branch still
// exists, as one outlives its branch on a node of a cluster until it is
// unpublished, and asks nothing of the branch.
func TestPortListRefusesABranchThatDoesNotExist(t *testing.T) {
	missing := errors.New("branch web@nosuch does not exist")
	for _, tc := range []struct {
		name        string
		args        []string
		exists      error
		wantStatus  int
		wantStdout  string
		wantStderr  string
		wantChecked []selector
	}{
		{name: "missing", args: []string{"web@nosuch"}, exists: missing, wantStatus: 1, wantStderr: "ttc: branch web@nosuch does not exist\n", wantChecked: []selector{{container: "web", branch: "nosuch"}}},
		{name: "missing json", args: []string{"--json", "web@nosuch"}, exists: missing, wantStatus: 1, wantStderr: "ttc: branch web@nosuch does not exist\n", wantChecked: []selector{{container: "web", branch: "nosuch"}}},
		{name: "unpublished", args: []string{"web@child"}, wantStdout: "TARGET", wantChecked: []selector{{container: "web", branch: "child"}}},
		{name: "unpublished json", args: []string{"--json", "web@child"}, wantStdout: "[]\n", wantChecked: []selector{{container: "web", branch: "child"}}},
		{name: "published", args: []string{"web@main"}, exists: missing, wantStdout: "web@main"},
		{name: "gone", args: []string{"web@gone"}, exists: errors.New("branch web@gone does not exist"), wantStdout: "web@gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{portBranchErr: tc.exists, portList: []ttcbundle.PortBinding{
				{HostIP: "127.0.0.1", HostPort: 8080, ContainerPort: 80, Protocol: "tcp", BranchID: "main"},
				{HostIP: "127.0.0.1", HostPort: 8081, ContainerPort: 80, Protocol: "tcp", BranchID: "gone"},
			}}
			var stdout, stderr bytes.Buffer
			status := runCommand(append([]string{"port", "ls"}, tc.args...), &stdout, &stderr, b)
			if status != tc.wantStatus || stderr.String() != tc.wantStderr {
				t.Fatalf("port ls %v: status=%d, stderr=%q; want %d, %q", tc.args, status, stderr.String(), tc.wantStatus, tc.wantStderr)
			}
			if tc.wantStdout == "" && stdout.Len() != 0 || !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("port ls %v: stdout=%q, want %q in it", tc.args, stdout.String(), tc.wantStdout)
			}
			if strings.Count(stdout.String(), "web@") > 1 {
				t.Errorf("port ls %v: stdout=%q lists more than its branch", tc.args, stdout.String())
			}
			if !slices.Equal(b.portBranchChecked, tc.wantChecked) {
				t.Errorf("port ls %v asked of %v, want %v", tc.args, b.portBranchChecked, tc.wantChecked)
			}
		})
	}
}

// A node tells whether a branch whose published ports a port ls lists exists,
// as a command of a branch that does not exist is refused, by its family's
// record on a single node, and by its placement, whatever its state, in a
// cluster, where the node holds no record of a branch placed on another.
func TestPortBranchExists(t *testing.T) {
	root := t.TempDir()
	bundleDir := filepath.Join(root, "containers", "web", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{ID: "web", Name: "web", BundleDir: bundleDir, NetworkMode: "ttc", Branches: []ttcbundle.BranchInfo{
		{ID: "main", State: "running", CreatedAt: time.Now()},
		{ID: "x", State: "exited", CreatedAt: time.Now()},
	}}
	if err := writeCurrentBundleFixture(filepath.Join(root, "containers", "web", "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, placement := range []cluster.PlacementRecord{
		{FamilyID: "family", FamilyName: "app", BranchID: "main", PhysicalContainer: "physical", PhysicalBranch: "main", OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning},
		{FamilyID: "family", FamilyName: "app", BranchID: "x", State: cluster.PlacementUnplaced},
	} {
		if _, err := placements.Create(placement, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	single := &runtimeBackend{dataRoot: root, portIngress: newPortIngressManager(&daemonServer{dataRoot: root})}
	clustered := &runtimeBackend{dataRoot: root, portIngress: newPortIngressManager(&daemonServer{dataRoot: root, clusterPlacements: placements})}
	unreadable := &runtimeBackend{dataRoot: root, portIngress: newPortIngressManager(&daemonServer{dataRoot: root, clusterPlacements: unreadablePlacements{placements}})}
	standalone := newPortIngressManager(&daemonServer{dataRoot: root})
	notFound := (&ttcbundle.NotFoundError{Identifier: "nosuch"}).Error()
	for _, tc := range []struct {
		name    string
		exists  func(selector) error
		target  selector
		wantErr string
	}{
		{name: "single main", exists: single.portBranchExists, target: selector{container: "web", branch: "main"}},
		{name: "single exited", exists: single.portBranchExists, target: selector{container: "web", branch: "x"}},
		{name: "single missing", exists: single.portBranchExists, target: selector{container: "web", branch: "nosuch"}, wantErr: "branch web@nosuch does not exist"},
		{name: "single removed", exists: single.portBranchExists, target: selector{container: "web", branch: "y"}, wantErr: "branch web@y does not exist"},
		{name: "single other family", exists: single.portBranchExists, target: selector{container: "nosuch", branch: "main"}, wantErr: notFound},
		{name: "cluster main", exists: clustered.portBranchExists, target: selector{container: "app", branch: "main"}},
		{name: "cluster unplaced", exists: clustered.portBranchExists, target: selector{container: "app", branch: "x"}},
		{name: "cluster by ID", exists: clustered.portBranchExists, target: selector{container: "family", branch: "x"}},
		{name: "cluster missing", exists: clustered.portBranchExists, target: selector{container: "app", branch: "nosuch"}, wantErr: "branch app@nosuch does not exist"},
		{name: "cluster record only", exists: clustered.portBranchExists, target: selector{container: "web", branch: "main"}, wantErr: `container "web" does not exist`},
		{name: "cluster unreadable", exists: unreadable.portBranchExists, target: selector{container: "app", branch: "main"}, wantErr: "reading placement: input/output error"},
		{name: "router main", exists: standalone.Exists, target: selector{container: "web", branch: "main"}},
		{name: "router missing", exists: standalone.Exists, target: selector{container: "web", branch: "nosuch"}, wantErr: "branch web@nosuch does not exist"},
		{name: "router other family", exists: standalone.Exists, target: selector{container: "nosuch", branch: "main"}, wantErr: notFound},
		{name: "no ingress", exists: (*portIngressManager)(nil).Exists, target: selector{container: "web", branch: "main"}, wantErr: "published-port ingress is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.exists(tc.target)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("exists(%s)=%v, want %q", tc.target, err, tc.wantErr)
			}
		})
	}
}

// A port command of a family that does not exist, on a node of a cluster, is
// refused as every other command of one is, where it said "file does not
// exist"; one of a branch its family's placements lack, as one of a branch
// that does not exist.
func TestPortCommandsOfAFamilyThatDoesNotExist(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "app", BranchID: "main", PhysicalContainer: "physical", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	manager := newPortIngressManager(&daemonServer{clusterPlacements: placements})
	defer manager.Close()
	binding := ttcbundle.PortBinding{HostIP: "127.0.0.1", HostPort: 1, ContainerPort: 80, Protocol: "tcp"}
	missing := selector{container: "nosuch", branch: "main"}
	notFound := `container "nosuch" does not exist`
	for _, tc := range []struct {
		name    string
		run     func() error
		wantErr string
	}{
		{name: "publish", run: func() error { return manager.Publish(missing, binding) }, wantErr: notFound},
		{name: "unpublish", run: func() error { return manager.Unpublish(missing, binding) }, wantErr: notFound},
		{name: "ls", run: func() error { _, err := manager.List("nosuch"); return err }, wantErr: notFound},
		{name: "exists", run: func() error { return manager.Exists(missing) }, wantErr: notFound},
		{name: "publish of a missing branch", run: func() error {
			return manager.Publish(selector{container: "app", branch: "nosuch"}, binding)
		}, wantErr: "branch app@nosuch does not exist"},
		{name: "publish of an unreadable catalog", run: func() error {
			return newPortIngressManager(&daemonServer{clusterPlacements: unlistablePlacements{placements}}).Publish(missing, binding)
		}, wantErr: "listing placements: input/output error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("err=%v, want %q", err, tc.wantErr)
			}
			if tc.wantErr == notFound && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("err=%v is not os.ErrNotExist", err)
			}
		})
	}
}

// unlistablePlacements is a placement catalog whose placements cannot be
// listed.
type unlistablePlacements struct {
	cluster.PlacementCatalog
}

func (unlistablePlacements) List() ([]cluster.PlacementRecord, error) {
	return nil, errors.New("input/output error")
}

// unreadablePlacements is a placement catalog whose placements cannot be read
// one by one.
type unreadablePlacements struct {
	cluster.PlacementCatalog
}

func (unreadablePlacements) Lookup(family, branch string) (*cluster.PlacementRecord, error) {
	return nil, errors.New("reading placement: input/output error")
}

func TestParsePublishedPortsAssignsInitialBranch(t *testing.T) {
	bindings, err := parsePublishedPorts([]string{"127.0.0.1:8080:80"})
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].BranchID != "main" {
		t.Fatalf("bindings = %+v, want one main-branch binding", bindings)
	}
}

func TestWriteTree(t *testing.T) {
	created := time.Date(2026, 7, 17, 8, 9, 10, 123, time.UTC)
	families := []Family{{
		ID:    "web",
		State: "running",
		Branches: []Branch{
			{ID: "retry", ParentID: "test-a", State: "running", ForkTotalNS: 2_000_000, SourceDowntimeNS: 1_000_000},
			{ID: "test-b", ParentID: "main", State: "paused"},
			{ID: "main", State: "running", CreatedAt: created, InitPID: 1, InitState: "running", MemorySharing: "cow"},
			{ID: "test-a", ParentID: "main", State: "paused"},
		},
	}}
	var out bytes.Buffer
	writeTree(&out, families)
	want := "web (running)\n" +
		"└── main running pid1=running(1) memory=cow created=2026-07-17T08:09:10.000000123Z\n" +
		"    ├── test-a paused\n" +
		"    │   └── retry running fork=2ms downtime=1ms\n" +
		"    └── test-b paused\n"
	if got := out.String(); got != want {
		t.Errorf("writeTree output:\n%s\nwant:\n%s", got, want)
	}
}

func TestEnrichPersistentBranchDiagnosticsAcrossNodes(t *testing.T) {
	family := Family{Branches: []Branch{
		{ID: "a1", NodeID: "node-a", State: "running"},
		{ID: "a2", NodeID: "node-a", State: "paused"},
		{ID: "b1", NodeID: "node-b", State: "running"},
		{ID: "cold", State: "dehydrated"},
		{ID: "done", State: "exited"},
		{ID: "observed", NodeID: "node-b", State: "running", InitPID: 7, InitState: "exited", MemorySharing: "cow"},
	}}
	enrichPersistentBranchDiagnostics(&family)
	byID := make(map[string]Branch)
	for _, branch := range family.Branches {
		byID[branch.ID] = branch
	}
	for _, id := range []string{"a1", "a2"} {
		if got := byID[id]; got.InitPID != 1 || got.InitState != got.State || got.MemorySharing != "cow" {
			t.Errorf("%s diagnostics=%+v", id, got)
		}
	}
	if got := byID["b1"]; got.InitPID != 1 || got.InitState != "running" || got.MemorySharing != "cow" {
		// observed is another live Kernel on node-b even though its runtime
		// supplied diagnostics must remain untouched below.
		t.Errorf("b1 diagnostics=%+v", got)
	}
	if got := byID["cold"]; got.InitState != "unknown" || got.MemorySharing != "unknown" {
		t.Errorf("cold diagnostics=%+v", got)
	}
	if got := byID["done"]; got.InitState != "exited" || got.MemorySharing != "released" {
		t.Errorf("done diagnostics=%+v", got)
	}
	if got := byID["observed"]; got.InitPID != 7 || got.InitState != "exited" || got.MemorySharing != "cow" {
		t.Errorf("runtime diagnostics were overwritten: %+v", got)
	}
}

func TestListJSONIncludesBranchParentage(t *testing.T) {
	b := &fakeBackend{families: []Family{{
		ID: "web", State: "running",
		Branches: []Branch{
			{ID: "main", State: "running"},
			{ID: "child", ParentID: "main", State: "paused"},
		},
	}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"ls", "--json"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ls --json status=%d, stderr=%q", status, stderr.String())
	}
	var families []struct {
		Branches []map[string]any `json:"branches"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &families); err != nil {
		t.Fatalf("decoding ls JSON: %v", err)
	}
	if got := families[0].Branches[0]["parent"]; got != nil {
		t.Errorf("root parent=%v, want omitted", got)
	}
	child := families[0].Branches[1]
	if child["parent"] != "main" {
		t.Errorf("child parentage=%v, want parent main", child)
	}
	if _, ok := child["parent_id"]; ok {
		t.Errorf("child parentage=%v, parent_id must not be emitted", child)
	}
}

func TestStoppedStateIsExposedAsExited(t *testing.T) {
	container := ttcbundle.ContainerInfo{
		ID: "legacy", Name: "legacy", State: "stopped",
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "stopped"}},
	}
	inspected := buildInspectInfo(container, nil, nil, "")
	if got := inspected.State.Status; got != "exited" {
		t.Fatalf("inspect state=%q, want exited", got)
	}
	if got := inspected.TTC.Container.State; got != "exited" {
		t.Fatalf("persistent container state=%q, want exited", got)
	}
	if got := inspected.TTC.Container.Branches[0].State; got != "exited" {
		t.Fatalf("persistent branch state=%q, want exited", got)
	}
}

func TestPsFiltersAndUsesQualifiedSelectors(t *testing.T) {
	b := &fakeBackend{families: []Family{
		{ID: "web", State: "running", Branches: []Branch{
			{ID: "main", State: "running"},
			{ID: "child", ParentID: "main", State: "paused"},
			{ID: "old", ParentID: "main", State: "exited"},
		}},
		{ID: "prepared", State: "created", Branches: []Branch{{ID: "main", State: "created"}}},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"ps", "--quiet"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "web@main\nweb@child\n"; got != want {
		t.Errorf("ps --quiet=%q, want %q", got, want)
	}
	stdout.Reset()
	if status := runCommand([]string{"ps", "--all", "--quiet"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps --all status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "web@main\nweb@child\nweb@old\nprepared@main\n"; got != want {
		t.Errorf("ps --all --quiet=%q, want %q", got, want)
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"ps", "-aq"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps -aq status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "web@main\nweb@child\nweb@old\nprepared@main\n"; got != want {
		t.Errorf("ps -aq=%q, want %q", got, want)
	}
}

func TestPsSizeUsesBranchAccounting(t *testing.T) {
	b := &fakeBackend{
		families: []Family{
			{Name: "web", ImageSize: 1000000, Branches: []Branch{
				{ID: "main", State: "running"},
				{ID: "child", State: "paused"},
				{ID: "old", State: "exited"},
			}},
			{Name: "prepared", ImageSize: 2000000, Branches: []Branch{{ID: "main", State: "created"}}},
		},
		rootfsSizes: map[selector]uint64{
			{container: "web", branch: "main"}:  4096,
			{container: "web", branch: "child"}: 8192,
		},
	}
	var stdout, stderr bytes.Buffer
	args := []string{"ps", "--all", "--size", "--format", "{{.Names}}|{{.Size}}|{{.SizeRW}}|{{.SizeRootFS}}"}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps --size status=%d, stderr=%q", status, stderr.String())
	}
	want := "web@main|4.1kB (virtual 1MB)|4096|1004096\n" +
		"web@child|8.19kB (virtual 1.01MB)|8192|1008192\n" +
		"web@old|- (virtual 1MB)|0|1000000\n" +
		"prepared@main|0B (virtual 2MB)|0|2000000\n"
	if got := stdout.String(); got != want {
		t.Errorf("ps --size=%q, want %q", got, want)
	}
	wantCalls := []selector{{container: "web", branch: "main"}, {container: "web", branch: "child"}}
	if !reflect.DeepEqual(b.sizeCalls, wantCalls) {
		t.Errorf("size calls=%+v, want %+v", b.sizeCalls, wantCalls)
	}

	b.sizeCalls = nil
	stdout.Reset()
	if status := runCommand([]string{"ps", "--size", "--quiet"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps --size --quiet status=%d, stderr=%q", status, stderr.String())
	}
	if len(b.sizeCalls) != 0 {
		t.Errorf("quiet ps performed invisible size calls: %+v", b.sizeCalls)
	}
}

func TestPsDockerFiltersLatestAndFormatting(t *testing.T) {
	base := time.Date(2026, time.July, 17, 0, 0, 0, 0, time.UTC)
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	b := &fakeBackend{families: []Family{
		{
			ID: "web", Image: "docker.io/library/alpine:3.20", Digest: digest,
			CreatedAt: base,
			Branches: []Branch{
				{ID: "main", State: "running", CreatedAt: base},
				{ID: "child", ParentID: "main", State: "paused", CreatedAt: base.Add(2 * time.Hour)},
				{ID: "old", ParentID: "main", State: "exited", CreatedAt: base.Add(time.Hour)},
			},
		},
		{
			ID: "newest", Image: "docker.io/library/busybox:1.36",
			CreatedAt: base.Add(3 * time.Hour),
			Branches:  []Branch{{ID: "main", State: "created", CreatedAt: base.Add(3 * time.Hour)}},
		},
	}}
	var stdout, stderr bytes.Buffer
	args := []string{
		"ps", "--all",
		"--filter", "status=paused",
		"--filter", "ancestor=alpine:3.20",
		"--filter", "name=web@child",
		"--format", "{{.ID}}|{{.Image}}|{{.State}}|{{.ImageID}}",
	}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("filtered ps status=%d, stderr=%q", status, stderr.String())
	}
	want := "web@child|alpine:3.20|paused|0123456789ab\n"
	if got := stdout.String(); got != want {
		t.Errorf("filtered ps=%q, want %q", got, want)
	}

	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"ps", "--latest", "--quiet"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps --latest status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "newest@main\n"; got != want {
		t.Errorf("ps --latest=%q, want %q", got, want)
	}

	stdout.Reset()
	if status := runCommand([]string{"ps", "--last", "2", "--quiet"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps --last status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "newest@main\nweb@child\n"; got != want {
		t.Errorf("ps --last 2=%q, want %q", got, want)
	}

	stdout.Reset()
	if status := runCommand([]string{"ps", "--all", "--filter", "branch=child", "--format", "table {{.Names}}\t{{.Status}}"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("formatted ps status=%d, stderr=%q", status, stderr.String())
	}
	if got := stdout.String(); !strings.HasPrefix(got, "NAMES       STATUS\nweb@child   Up ") || !strings.HasSuffix(got, " (Paused)\n") {
		t.Errorf("formatted ps=%q, want the paused child up since it was made", got)
	}
}

// ps shows a container's command and labels as Docker's does, read only for
// a format or a filter that needs them, and filters by exit status and by
// labels, all of them, as Docker's does; a status filter shows exited
// branches without --all.
func TestPsCommandLabelsAndExitedAreDockers(t *testing.T) {
	three, zero := 3, 0
	b := &fakeBackend{
		families: []Family{
			{ID: "web", Branches: []Branch{{ID: "main", State: "running"}}},
			{ID: "done", Branches: []Branch{{ID: "main", State: "exited", ExitStatus: &three}}},
			{ID: "zero", Branches: []Branch{{ID: "main", State: "exited", ExitStatus: &zero}}},
			{ID: "made", Branches: []Branch{{ID: "main", State: "created"}}},
			// One that runs again, whose last exit is still on record.
			{ID: "again", Branches: []Branch{{ID: "main", State: "running", ExitStatus: &three}}},
		},
		configs: map[string]familyConfig{
			"web":  {Command: []string{"sh", "-c", `echo "two words" && exec sleep 120`}, Labels: map[string]string{"a": "2"}},
			"done": {Command: []string{"sh", "-c", "exit 3"}, Labels: map[string]string{"b": "x", "a": "1"}},
		},
	}
	ps := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if status := runCommand(append([]string{"ps"}, args...), &stdout, &stderr, b); status != 0 {
			t.Fatalf("ps %q: status=%d, stderr=%q", args, status, stderr.String())
		}
		return stdout.String()
	}
	if got := ps("-a", "--format", "{{.Names}}"); got != "web@main\ndone@main\nzero@main\nmade@main\nagain@main\n" || len(b.configCalls) != 0 {
		t.Errorf("ps -a=%q, with configurations read %q, want none read", got, b.configCalls)
	}
	want := `web@main|"sh -c 'echo \"two wo…"|a=2|2` + "\n" +
		`done@main|"sh -c 'exit 3'"|a=1,b=x|1` + "\n" +
		`zero@main|""||` + "\n" +
		`made@main|""||` + "\n" +
		`again@main|""||` + "\n"
	if got := ps("-a", "--format", `{{.Names}}|{{.Command}}|{{.Labels}}|{{.Label "a"}}`); got != want {
		t.Errorf("ps -a with commands and labels=\n%s\nwant\n%s", got, want)
	}
	if got, want := ps("--no-trunc", "--filter", "name=web", "--format", "{{.Command}}"), `"sh -c 'echo \"two words\" && exec sleep 120'"`+"\n"; got != want {
		t.Errorf("ps --no-trunc command=%q, want %q", got, want)
	}
	// As Docker's, the JSON of a row escapes <, > and & as HTML, and the json
	// of a field's value does not.
	if got, want := ps("--no-trunc", "--filter", "name=web", "--format", "{{json .Command}}"), `"\"sh -c 'echo \\\"two words\\\" && exec sleep 120'\""`+"\n"; got != want {
		t.Errorf("ps json of a command=%q, want %q", got, want)
	}
	// A format of a whole row shows its command and labels, as Docker's
	// does.
	if got := ps("--no-trunc", "--filter", "name=web", "--format", "{{json .}}"); !strings.Contains(got, `\u0026\u0026 exec sleep 120`) || strings.Contains(got, "&&") || !strings.Contains(got, `"labels":"a=2"`) {
		t.Errorf("ps json of a row=%q, want its command, with & escaped, and its labels", got)
	}
	for _, test := range []struct{ format, want string }{
		{`{{json $}}`, `"labels":"a=2"`},
		{`{{$.Labels}}`, "a=2"},
		{`{{with $.State}}{{$.Labels}}{{end}}`, "a=2"},
		{`{{if false}}{{else}}{{.Label "a"}}{{end}}`, "2"},
		{`{{"" | printf "%s%s" .Labels}}`, "a=2"},
		{`{{.Label "a"}}`, "2"},
	} {
		if got := ps("--filter", "name=web", "--format", test.format); !strings.Contains(got, test.want) {
			t.Errorf("ps --format %q=%q, want %q", test.format, got, test.want)
		}
	}
	b.configCalls = nil
	if got, want := ps("--filter", "name=web", "--format", `{{.Names}}|{{with $.State}}{{len "x"}}{{end}}|{{json .Status | len | printf "%T"}}`), "web@main|1|int\n"; got != want || len(b.configCalls) != 0 {
		t.Errorf("ps without commands or labels=%q, with configurations read %q; want %q, none read", got, b.configCalls, want)
	}
	if got, want := ps("--filter", "name=web", "--format", `table {{.Command}}\t{{.Labels}}\t{{.Label "a"}}`), "COMMAND                   LABELS    a\n"+`"sh -c 'echo \"two wo…"   a=2       2`+"\n"; got != want {
		t.Errorf("ps table of commands and labels=%q, want %q", got, want)
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"-a", "--filter", "exited=3"}, "done@main\n"},
		{[]string{"--filter", "exited=3"}, ""},
		{[]string{"-a", "--filter", "exited=0"}, "zero@main\n"},
		{[]string{"-a", "--filter", "exited=0", "--filter", "exited=3"}, "done@main\nzero@main\n"},
		{[]string{"-a", "--filter", "label=a", "--filter", "label=b"}, "done@main\n"},
		{[]string{"-a", "--filter", "label=a=2"}, "web@main\n"},
		{[]string{"-a", "--filter", "label=a=1", "--filter", "label=a=2"}, ""},
		{[]string{"--filter", "status=exited"}, "done@main\nzero@main\n"},
	} {
		if got := ps(append(test.args, "--format", "{{.Names}}")...); got != test.want {
			t.Errorf("ps %q=%q, want %q", test.args, got, test.want)
		}
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"ps", "-a", "--filter", "exited=x"}, &stdout, &stderr, b); status != 1 || !strings.Contains(stderr.String(), `invalid filter 'exited=x': strconv.Atoi: parsing "x": invalid syntax`) {
		t.Errorf("ps with an exit status that is none: status=%d, stderr=%q", status, stderr.String())
	}
}

// A ps format is taken as Docker's formatter takes one: \t and \n, which a
// shell's quotes keep, are a tab and a newline; a table's columns are
// aligned as Docker's, with its headers; a bare "table" is the default
// table; and each row ends with a newline of its own.
func TestPsFormatIsDockers(t *testing.T) {
	b := &fakeBackend{families: []Family{
		{ID: "web", Image: "docker.io/library/alpine:3.20", Branches: []Branch{{ID: "main", State: "running"}}},
		{ID: "database", Image: "docker.io/library/postgres:16", Branches: []Branch{{ID: "main", State: "running"}}},
	}}
	for _, test := range []struct {
		format string
		want   string
	}{
		{`table {{.Names}}\t{{.Image}}`, "NAMES           IMAGE\nweb@main        alpine:3.20\ndatabase@main   postgres:16\n"},
		{`table{{.ID}}`, "CONTAINER ID\nweb@main\ndatabase@main\n"},
		{`{{.Names}}\t{{.Image}}`, "web@main\talpine:3.20\ndatabase@main\tpostgres:16\n"},
		{`{{.Names}}\n`, "web@main\n\ndatabase@main\n\n"},
	} {
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{"ps", "--format", test.format}, &stdout, &stderr, b); status != 0 {
			t.Fatalf("ps --format %q: status=%d, stderr=%q", test.format, status, stderr.String())
		}
		if got := stdout.String(); got != test.want {
			t.Errorf("ps --format %q=%q, want %q", test.format, got, test.want)
		}
	}
	var table, bare, stderr bytes.Buffer
	if status := runCommand([]string{"ps"}, &table, &stderr, b); status != 0 {
		t.Fatalf("ps: status=%d, stderr=%q", status, stderr.String())
	}
	if status := runCommand([]string{"ps", "--format", "table"}, &bare, &stderr, b); status != 0 || bare.String() != table.String() {
		t.Errorf("ps --format table: status=%d, stdout=%q, want the default table %q", status, bare.String(), table.String())
	}
	// A row that fails its format writes nothing, as Docker's does.
	var failed bytes.Buffer
	if status := runCommand([]string{"ps", "--format", "{{.Names}}{{if eq .Branch \"main\"}}{{.Nosuch}}{{end}}"}, &failed, &stderr, b); status == 0 || failed.Len() != 0 {
		t.Errorf("ps with a failing format: status=%d, stdout=%q", status, failed.String())
	}
}

// A branch's status is Docker's: up for how long since it last started, a
// fork that has not since it was made, and paused as well, or exited with its
// status how long ago; and its age is as Docker's.
func TestPsStatusIsDockers(t *testing.T) {
	now := time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)
	started := now.Add(-5 * time.Second)
	restarted := now.Add(-30 * time.Second)
	exited := now.Add(-90 * time.Second)
	status := 3
	families := []Family{{
		ID: "web", CreatedAt: now.Add(-time.Hour), StartedAt: &started,
		Branches: []Branch{
			{ID: "main", State: "running", CreatedAt: now.Add(-time.Hour)},
			{ID: "child", State: "paused", CreatedAt: now.Add(-2 * time.Hour)},
			{ID: "done", State: "exited", ExitStatus: &status, ExitedAt: &exited, CreatedAt: now.Add(-3 * 24 * time.Hour)},
			{ID: "old", State: "exited", ExitStatus: &status, CreatedAt: now.Add(-500 * time.Millisecond)},
			{ID: "made", State: "created", CreatedAt: now.Add(-time.Second)},
			{ID: "again", State: "running", CreatedAt: now.Add(-time.Hour), StartedAt: &restarted},
		},
	}}
	var got []string
	for _, row := range psRows(families, now, false) {
		got = append(got, row.Names+"|"+row.Status+"|"+row.RunningFor)
	}
	want := []string{
		"web@main|Up 5 seconds|About an hour ago",
		"web@child|Up 2 hours (Paused)|2 hours ago",
		"web@done|Exited (3) About a minute ago|3 days ago",
		"web@old|Exited (3)|Less than a second ago",
		"web@made|Created|1 second ago",
		"web@again|Up 30 seconds|About an hour ago",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ps rows=%q, want %q", got, want)
	}
	// Main's start is its own, as a fork's is, before the family's, which
	// a record of an earlier build has of main alone.
	families[0].Branches[0].StartedAt = &restarted
	if rows := psRows(families, now, false); rows[0].Status != "Up 30 seconds" {
		t.Errorf("main branch status after its start=%q, want Up 30 seconds", rows[0].Status)
	}
	families[0].Branches[0].StartedAt = nil
	if view := persistentBranchView(ttcbundle.BranchInfo{ID: "again", State: "running", StartedAt: &restarted}); view.StartedAt == nil || !view.StartedAt.Equal(restarted) {
		t.Errorf("a branch's view has started at %v, want %v", view.StartedAt, restarted)
	}
	// The branches ps lists have their exits' times from their records.
	if view := persistentBranchView(ttcbundle.BranchInfo{ID: "done", State: "exited", ExitStatus: &status, ExitedAt: &exited}); view.ExitedAt == nil || !view.ExitedAt.Equal(exited) {
		t.Errorf("a branch's view has exited at %v, want %v", view.ExitedAt, exited)
	}
	// A main branch whose start is not recorded is up since it was made.
	families[0].StartedAt = nil
	if rows := psRows(families, now, false); rows[0].Status != "Up About an hour" {
		t.Errorf("main branch status without a start=%q, want Up About an hour", rows[0].Status)
	}
	for _, test := range []struct {
		age  time.Duration
		want string
	}{
		{0, "Less than a second"},
		{999 * time.Millisecond, "Less than a second"},
		{time.Second, "1 second"},
		{59 * time.Second, "59 seconds"},
		{60 * time.Second, "About a minute"},
		{119 * time.Second, "About a minute"},
		{2 * time.Minute, "2 minutes"},
		{59 * time.Minute, "59 minutes"},
		{89 * time.Minute, "About an hour"},
		{90 * time.Minute, "2 hours"},
		{47 * time.Hour, "47 hours"},
		{48 * time.Hour, "2 days"},
		{13 * 24 * time.Hour, "13 days"},
		{14 * 24 * time.Hour, "2 weeks"},
		{59 * 24 * time.Hour, "8 weeks"},
		{60 * 24 * time.Hour, "2 months"},
		{729 * 24 * time.Hour, "24 months"},
		{730 * 24 * time.Hour, "2 years"},
	} {
		if got := humanDuration(test.age); got != test.want {
			t.Errorf("humanDuration(%v)=%q, want %q", test.age, got, test.want)
		}
	}
}

func TestPsJSONAndNoTruncImageID(t *testing.T) {
	containerID := strings.Repeat("d", 64)
	created := time.Date(2026, time.July, 17, 1, 2, 3, 0, time.UTC)
	digest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	b := &fakeBackend{families: []Family{{
		ID: containerID, Name: "demo", Image: "docker.io/example/demo:v1", Digest: digest, CreatedAt: created,
		Branches: []Branch{{ID: "main", State: "running", CreatedAt: created}},
	}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"ps", "--format", "json", "--no-trunc"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("ps json status=%d, stderr=%q", status, stderr.String())
	}
	var row map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &row); err != nil {
		t.Fatalf("decoding ps JSON %q: %v", stdout.String(), err)
	}
	if row["id"] != containerID+"@main" || row["names"] != "demo@main" || row["container"] != "demo" || row["image"] != "example/demo:v1" || row["image_id"] != digest {
		t.Errorf("ps JSON row=%+v", row)
	}
	if row["created_at"] != created.Format(time.RFC3339Nano) {
		t.Errorf("created_at=%v, want %s", row["created_at"], created.Format(time.RFC3339Nano))
	}
}

func TestPsRejectsInvalidFiltersAndSelection(t *testing.T) {
	tests := [][]string{
		{"ps", "--filter", "missing-equals"},
		{"ps", "--filter", "unknown=value"},
		{"ps", "--filter", "name=["},
		{"ps", "--last", "-2"},
		{"ps", "--latest", "--last", "2"},
	}
	for _, args := range tests {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 1 {
			t.Errorf("%v status=%d, want 1", args, status)
		}
		if b.families == nil && stdout.Len() != 0 {
			t.Errorf("%v unexpectedly wrote %q", args, stdout.String())
		}
	}
}

func TestTopTableAndJSON(t *testing.T) {
	b := &fakeBackend{processList: []ProcessInfo{{
		UID: 1000, PID: 7, PPID: 1, PGID: 7, Threads: []int32{7, 8},
		C: 3, TTY: "?", STime: "12:34", Time: "9ms", Cmd: "worker",
	}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"top", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("top status=%d, stderr=%q", status, stderr.String())
	}
	if b.processTarget != (selector{container: "web", branch: "child"}) {
		t.Errorf("top target=%+v", b.processTarget)
	}
	// As Docker's, its columns are those of ps -ef, spaced as Docker's.
	header := fmt.Sprintf("%-20s%-20s%-20s%-20s%-20s%-20s%-20s%s\n", "UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD")
	row := fmt.Sprintf("%-20s%-20s%-20s%-20s%-20s%-20s%-20s%s\n", "1000", "7", "1", "3", "12:34", "?", "9ms", "worker")
	if got := stdout.String(); got != header+row {
		t.Errorf("top output=%q, want %q", got, header+row)
	}
	for _, options := range [][]string{{"-ef"}, {"-f"}, {"-e"}} {
		stdout.Reset()
		if status := runCommand(append([]string{"top", "web@child"}, options...), &stdout, &stderr, b); status != 0 || stdout.String() != header+row {
			t.Errorf("top %q: status=%d, output=%q, want %q", options, status, stdout.String(), header+row)
		}
	}
	stdout.Reset()
	if status := runCommand([]string{"top", "--json", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("top --json status=%d, stderr=%q", status, stderr.String())
	}
	var got []ProcessInfo
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || !reflect.DeepEqual(got, b.processList) {
		t.Errorf("top JSON=%+v err=%v, want %+v", got, err, b.processList)
	}

	stdout.Reset()
	if status := runCommand([]string{"top", "web@child", "-eo", "pid,ppid,nlwp,pcpu,comm"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("top -eo status=%d, stderr=%q", status, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || !reflect.DeepEqual(strings.Fields(lines[0]), []string{"PID", "PPID", "NLWP", "%CPU", "COMMAND"}) || !reflect.DeepEqual(strings.Fields(lines[1]), []string{"7", "1", "2", "3", "worker"}) {
		t.Errorf("top -eo output=%q", stdout.String())
	}

	stdout.Reset()
	if status := runCommand([]string{"top", "web@child", "-o", "user=OWNER", "-opid,args"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("top repeated -o status=%d, stderr=%q", status, stderr.String())
	}
	lines = strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || !reflect.DeepEqual(strings.Fields(lines[0]), []string{"OWNER", "PID", "COMMAND"}) || !reflect.DeepEqual(strings.Fields(lines[1]), []string{"1000", "7", "worker"}) {
		t.Errorf("top repeated -o output=%q", stdout.String())
	}
}

func TestTopRejectsUnsupportedProcessOptions(t *testing.T) {
	for _, args := range [][]string{
		{"top", "web", "aux"},
		{"top", "web", "-o", "pid,rss"},
		{"top", "web", "-o"},
		{"top", "--json", "web", "-ef"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 1 {
			t.Errorf("%q status=%d, want 1", args, status)
		}
		if b.processTarget != (selector{}) {
			t.Errorf("%q queried backend before rejecting options", args)
		}
	}
}

func TestCommandsUseQualifiedBranchesAndBareForkDestination(t *testing.T) {
	b := &fakeBackend{families: []Family{{ID: "web", State: "running", Branches: []Branch{{ID: "main", State: "running"}}}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--paused", "web@main", "test-a"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
	}
	if got := stdout.String(); got != "web@test-a\n" {
		t.Errorf("fork output=%q, want %q", got, "web@test-a\n")
	}
	if b.forkSource != (selector{container: "web", branch: "main"}) || b.forkDestination != "test-a" || !b.forkPaused {
		t.Errorf("fork call = source %+v destination %q paused=%t", b.forkSource, b.forkDestination, b.forkPaused)
	}

	stdout.Reset()
	if status := runCommand([]string{"pause", "web@test-a"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("pause status=%d, stderr=%q", status, stderr.String())
	}
	if b.paused != (selector{container: "web", branch: "test-a"}) {
		t.Errorf("pause target=%+v", b.paused)
	}

	stdout.Reset()
	if status := runCommand([]string{"resume", "web@test-a"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("resume status=%d, stderr=%q", status, stderr.String())
	}
	if b.resumed != (selector{container: "web", branch: "test-a"}) {
		t.Errorf("resume target=%+v", b.resumed)
	}

	stdout.Reset()
	b.resumed = selector{}
	if status := runCommand([]string{"unpause", "web@test-a"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("unpause status=%d, stderr=%q", status, stderr.String())
	}
	if b.resumed != (selector{container: "web", branch: "test-a"}) {
		t.Errorf("unpause target=%+v", b.resumed)
	}

	stdout.Reset()
	if status := runCommand([]string{"rm", "web@test-a"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("branch-targeted rm status=%d, stderr=%q", status, stderr.String())
	}
	if b.destroyed != (selector{container: "web", branch: "test-a"}) {
		t.Errorf("destroy target=%+v", b.destroyed)
	}
	if b.destroyForce {
		t.Error("branch-targeted rm without -f forced removal")
	}
}

func TestForkRejectsRemovedCheckFlag(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--check", "web"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("fork accepted the removed --check flag")
	}
	if b.forkDestination != "" {
		t.Fatalf("removed --check flag attempted a fork to %q", b.forkDestination)
	}
	if !strings.Contains(stderr.String(), "flag provided but not defined: -check") {
		t.Fatalf("stderr=%q, want unknown --check flag", stderr.String())
	}
}

func TestForkGeneratesDestination(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
	}
	if !strings.HasPrefix(b.forkDestination, "fork-") {
		t.Errorf("generated destination %q does not start with fork-", b.forkDestination)
	}
	if got := stdout.String(); got != "web@"+b.forkDestination+"\n" {
		t.Errorf("fork output=%q, want %q", got, "web@"+b.forkDestination+"\n")
	}
}

func TestForkCreatesSiblingBatch(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--paused", "web@main", "a", "b", "c"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := b.forkDestinations, []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fork destinations=%q, want %q", got, want)
	}
	if !b.forkPaused {
		t.Fatal("batch fork did not preserve --paused")
	}
	if got, want := stdout.String(), "web@a\nweb@b\nweb@c\n"; got != want {
		t.Errorf("fork output=%q, want %q", got, want)
	}
}

type fakeDistributedBackend struct {
	*fakeBackend
	source           selector
	targetNode       string
	targetContainer  string
	targetContainers []string
	targetPaused     bool
}

type fakeElasticNodeBackend struct {
	*fakeBackend
	stoppedNode  string
	stoppedMode  string
	stoppedLocal bool
	removedNode  string
}

func (*fakeElasticNodeBackend) clusterNodes() ([]cluster.NodeRecord, error) { return nil, nil }
func (b *fakeElasticNodeBackend) removeNode(node string) error {
	b.removedNode = node
	return nil
}
func (b *fakeElasticNodeBackend) stopNode(node, mode string, local bool) ([]selector, error) {
	b.stoppedNode, b.stoppedMode, b.stoppedLocal = node, mode, local
	return nil, nil
}
func (*fakeElasticNodeBackend) rebalanceNode(string, string, bool) (cluster.FixedTerminalPlan, error) {
	return cluster.FixedTerminalPlan{}, nil
}
func (*fakeElasticNodeBackend) plannerSnapshot(string, bool) (cluster.PlannerSnapshot, error) {
	return cluster.PlannerSnapshot{}, nil
}

func TestNodeStopAcceptsPolicyAfterNode(t *testing.T) {
	b := &fakeElasticNodeBackend{fakeBackend: &fakeBackend{}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"node", "stop", "node-b", "--migrate-all"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("node stop status=%d stderr=%q", status, stderr.String())
	}
	if b.stoppedNode != "node-b" || b.stoppedMode != "migrate" || b.stoppedLocal {
		t.Fatalf("node stop call=(%q, %q, %t)", b.stoppedNode, b.stoppedMode, b.stoppedLocal)
	}
}

func TestNodeRemoveForgetsOfflineIdentity(t *testing.T) {
	b := &fakeElasticNodeBackend{fakeBackend: &fakeBackend{}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"node", "rm", "node-b"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("node rm status=%d stderr=%q", status, stderr.String())
	}
	if b.removedNode != "node-b" || stdout.String() != "node-b\n" {
		t.Fatalf("node rm target=%q stdout=%q", b.removedNode, stdout.String())
	}
}

func (b *fakeDistributedBackend) forkRemote(source selector, targetNode, targetContainer string, paused bool) (selector, error) {
	b.source = source
	b.targetNode = targetNode
	b.targetContainer = targetContainer
	b.targetPaused = paused
	return parseSelector(targetContainer)
}

func (b *fakeDistributedBackend) forkRemoteMany(source selector, targetNode string, targetContainers []string, paused bool) ([]selector, error) {
	b.source = source
	b.targetNode = targetNode
	b.targetContainers = append([]string(nil), targetContainers...)
	b.targetPaused = paused
	results := make([]selector, len(targetContainers))
	for i, target := range targetContainers {
		parsed, err := parseSelector(target)
		if err != nil {
			return nil, err
		}
		results[i] = parsed
	}
	if len(targetContainers) == 1 {
		b.targetContainer = targetContainers[0]
	}
	return results, nil
}

func TestForkTargetsRemoteNode(t *testing.T) {
	b := &fakeDistributedBackend{fakeBackend: &fakeBackend{}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--paused", "--node", "node-b", "web@child", "remote"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
	}
	if b.source != (selector{container: "web", branch: "child"}) || b.targetNode != "node-b" || b.targetContainer != "web@remote" || !b.targetPaused {
		t.Fatalf("distributed fork call source=%+v node=%q container=%q paused=%t", b.source, b.targetNode, b.targetContainer, b.targetPaused)
	}
	if got, want := stdout.String(), "web@remote\n"; got != want {
		t.Fatalf("fork output=%q, want %q", got, want)
	}
}

func TestForkTargetsRemoteSiblingBatch(t *testing.T) {
	b := &fakeDistributedBackend{fakeBackend: &fakeBackend{}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--node", "node-b", "web@main", "remote-a", "remote-b"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := b.targetContainers, []string{"web@remote-a", "web@remote-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("distributed targets=%q, want %q", got, want)
	}
	if got, want := stdout.String(), "web@remote-a\nweb@remote-b\n"; got != want {
		t.Fatalf("fork output=%q, want %q", got, want)
	}
}

func TestForkGeneratesQualifiedRemoteDestination(t *testing.T) {
	b := &fakeDistributedBackend{fakeBackend: &fakeBackend{}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--node", "node-b", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
	}
	if !strings.HasPrefix(b.targetContainer, "web@fork-") {
		t.Fatalf("generated remote container=%q", b.targetContainer)
	}
	if got, want := stdout.String(), b.targetContainer+"\n"; got != want {
		t.Fatalf("fork output=%q, want %q", got, want)
	}
}

func TestForkRejectsQualifiedRemoteDestination(t *testing.T) {
	b := &fakeDistributedBackend{fakeBackend: &fakeBackend{}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"fork", "--node", "node-b", "web@main", "remote@second"}, &stdout, &stderr, b); status != 0 {
		if !strings.Contains(stderr.String(), "must be a branch name") {
			t.Fatalf("fork status=%d, stderr=%q", status, stderr.String())
		}
		return
	}
	t.Fatal("qualified remote destination was accepted")
}

func TestForkRejectsQualifiedLocalDestination(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	status := runCommand([]string{"fork", "web@main", "other@child"}, &stdout, &stderr, b)
	if status != 1 {
		t.Fatalf("status=%d, want 1", status)
	}
	if !strings.Contains(stderr.String(), "must be a branch name, not CONTAINER@BRANCH") {
		t.Errorf("stderr=%q", stderr.String())
	}
}

func TestRemoveAcceptsFamiliesAndQualifiedBranches(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	status := runCommand([]string{"rm", "web"}, &stdout, &stderr, b)
	if status != 0 || b.removed != "web" {
		t.Fatalf("family rm status=%d removed=%q stderr=%q", status, b.removed, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"rm", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("branch-targeted rm main status=%d, stderr=%q", status, stderr.String())
	}
	if b.destroyed != (selector{container: "web", branch: "main"}) {
		t.Errorf("destroy target=%+v", b.destroyed)
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"rm", "-f", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("forced branch-targeted rm main status=%d, stderr=%q", status, stderr.String())
	}
	if !b.destroyForce {
		t.Error("rm -f did not force branch removal")
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"rm", "-fv", "web"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("combined family rm flags status=%d, stderr=%q", status, stderr.String())
	}
	if !b.removeForce || !b.removeVolumes {
		t.Errorf("rm -fv parsed force=%t volumes=%t", b.removeForce, b.removeVolumes)
	}
}

// missingTargetsBackend is a fakeBackend without the containers in missing.
type volumesBackend struct {
	*fakeBackend
	volumes []ttcvolume.VolumeInfo
}

func (b *volumesBackend) createVolume(name string) (ttcvolume.VolumeInfo, error) {
	return ttcvolume.VolumeInfo{}, errors.New("not supported")
}

func (b *volumesBackend) listVolumes() ([]ttcvolume.VolumeInfo, error) {
	return b.volumes, nil
}

func (b *volumesBackend) removeVolume(string, bool) error { return errors.New("not supported") }

func (b *volumesBackend) volumeDriver() (string, error) { return "ttcvol", nil }

func TestVolumeListJSON(t *testing.T) {
	b := &volumesBackend{fakeBackend: &fakeBackend{}, volumes: []ttcvolume.VolumeInfo{{Name: "web"}, {Name: "db"}}}
	var out bytes.Buffer
	if err := runVolume([]string{"ls", "--json"}, &out, io.Discard, b); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), `[{"name":"db","driver":"ttcvol"},{"name":"web","driver":"ttcvol"}]`+"\n"; got != want {
		t.Errorf("volume ls --json = %q, want %q", got, want)
	}
	out.Reset()
	if err := runVolume([]string{"ls"}, &out, io.Discard, b); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "DRIVER  VOLUME NAME\nttcvol  db\nttcvol  web\n"; got != want {
		t.Errorf("volume ls = %q, want %q", got, want)
	}
	if err := runVolume([]string{"ls", "extra"}, &out, io.Discard, b); err == nil {
		t.Error("volume ls accepted an argument")
	}
}

// volume ls takes Docker's --quiet, --filter and --format, and volume inspect
// Docker's --format; an inspect of volumes some of which do not exist shows
// those that do and fails, as Docker's does.
func TestVolumeListAndInspectAsDockers(t *testing.T) {
	root := t.TempDir()
	b := &runtimeBackend{dataRoot: root, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	for _, name := range []string{"web-data", "db-data", "cache"} {
		if _, err := b.createVolume(name); err != nil {
			t.Fatalf("creating volume %s: %v", name, err)
		}
	}
	driver, err := b.volumeDriver()
	if err != nil {
		t.Fatal(err)
	}
	// A container uses db-data.
	containerDir := filepath.Join(root, "containers", "db")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "db", Name: "db", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
		Volumes:  []ttcbundle.ManagedVolume{{Name: "db-data", Destination: "/data"}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args   []string
		status int
		stdout string
		stderr string
	}{
		{[]string{"ls", "-q"}, 0, "cache\ndb-data\nweb-data\n", ""},
		{[]string{"ls", "-q", "--filter", "name=data"}, 0, "db-data\nweb-data\n", ""},
		{[]string{"ls", "-q", "-f", "name=^web", "-f", "name=^cache$"}, 0, "cache\nweb-data\n", ""},
		{[]string{"ls", "-q", "--filter", "dangling=true"}, 0, "cache\nweb-data\n", ""},
		{[]string{"ls", "-q", "--filter", "dangling=false"}, 0, "db-data\n", ""},
		{[]string{"ls", "-q", "--filter", "label=team"}, 0, "", ""},
		{[]string{"ls", "-q", "--filter", "driver=" + driver, "--filter", "name=cache"}, 0, "cache\n", ""},
		{[]string{"ls", "-q", "--filter", "driver=nosuch"}, 0, "", ""},
		{[]string{"ls", "--format", "{{.Name}} {{.Scope}}", "--filter", "name=cache"}, 0, "cache local\n", ""},
		{[]string{"ls", "--format", `table {{.Name}}\t{{.Driver}}`, "--filter", "name=cache"}, 0, "VOLUME NAME   DRIVER\ncache         " + driver + "\n", ""},
		{[]string{"ls", "--format", `table {{.Name}}\t{{.Label "team"}}\t{{.Links}}`, "--filter", "name=cache"}, 0, "VOLUME NAME   team      LINKS\ncache                   N/A\n", ""},
		{[]string{"ls", "--format", "json", "--filter", "name=cache"}, 0, `{"Availability":"N/A","Driver":"` + driver + `","Group":"N/A","Labels":"","Links":"N/A","Mountpoint":"","Name":"cache","Scope":"local","Size":"N/A","Status":"N/A"}` + "\n", ""},
		// As Docker's, a format but a table's shows over --quiet.
		{[]string{"ls", "-q", "--format", "{{.Driver}}", "--filter", "name=cache"}, 0, driver + "\n", ""},
		{[]string{"ls", "-q", "--format", "table", "--filter", "name=cache"}, 0, "cache\n", ""},
		{[]string{"ls", "--filter", "nosuch=1"}, 1, "", "ttc: unsupported volume ls filter \"nosuch\"\n"},
		// As Docker's, dangling is what its values of true or false say.
		{[]string{"ls", "-q", "--filter", "dangling=maybe", "--filter", "dangling=1"}, 0, "cache\nweb-data\n", ""},
		{[]string{"ls", "-q", "--filter", "dangling=0"}, 0, "db-data\n", ""},
		{[]string{"ls", "--filter", "dangling=maybe"}, 1, "", "ttc: invalid filter 'dangling=[maybe]'\n"},
		{[]string{"ls", "--filter", "dangling=true", "--filter", "dangling=0"}, 1, "", "ttc: invalid filter 'dangling=[true 0]'\n"},
		{[]string{"inspect", "-f", "{{.Name}} {{.Scope}}", "cache", "web-data"}, 0, "cache local\nweb-data local\n", ""},
		{[]string{"inspect", "--format", "{{json .Labels}}", "cache"}, 0, "{}\n", ""},
		{[]string{"inspect", "nosuch"}, 1, "[]\n", "ttc: volume \"nosuch\" does not exist\n"},
		{[]string{"inspect", "--format", "json", "nosuch"}, 1, "[]\n", "ttc: volume \"nosuch\" does not exist\n"},
		{[]string{"inspect", "-f", "{{.Name}}", "cache", "nosuch", "other"}, 1, "cache\n", "ttc: volume \"nosuch\" does not exist\nttc: volume \"other\" does not exist\n"},
		// As Docker's, a format that shows none shows an empty line, and one
		// of a field a volume has not fails.
		{[]string{"inspect", "-f", "{{.Name}}", "nosuch"}, 1, "\n", "ttc: volume \"nosuch\" does not exist\n"},
		{[]string{"inspect", "-f", "{{.Nosuch}}", "nosuch", "cache"}, 1, "\n", "ttc: volume \"nosuch\" does not exist\nttc: executing volume inspect format: template: volume inspect:1:2: executing \"volume inspect\" at <.Nosuch>: can't evaluate field Nosuch in type cmd.volumeInspect\n"},
		{[]string{"inspect", "-f", "{{if eq .Name \"cache\"}}{{.Nosuch}}{{end}}{{.Name}}", "cache", "web-data"}, 1, "web-data\n", "ttc: executing volume inspect format: template: volume inspect:1:25: executing \"volume inspect\" at <.Nosuch>: can't evaluate field Nosuch in type cmd.volumeInspect\n"},
		{[]string{"inspect", "-f", "{{.TTC.Nosuch}}", "cache"}, 0, "<no value>\n", ""},
		{[]string{"inspect", "-f", "{{", "cache"}, 1, "", "ttc: parsing volume inspect format: template: volume inspect:1: unclosed action\n"},
		// As Docker's, flags may follow the names.
		{[]string{"inspect", "cache", "web-data", "--format", "{{.Name}}"}, 0, "cache\nweb-data\n", ""},
		{[]string{"rm", "nosuch", "-f"}, 0, "nosuch\n", ""},
	} {
		var stdout, stderr bytes.Buffer
		status := runCommand(append([]string{"volume"}, test.args...), &stdout, &stderr, b)
		if status != test.status || stdout.String() != test.stdout || stderr.String() != test.stderr {
			t.Errorf("volume %q: status=%d, stdout=%q, stderr=%q; want %d, %q, %q", test.args, status, stdout.String(), stderr.String(), test.status, test.stdout, test.stderr)
		}
	}
	// --format json gives the volumes on a line.
	var stdout bytes.Buffer
	if status := runCommand([]string{"volume", "inspect", "--format", "json", "cache", "web-data"}, &stdout, io.Discard, b); status != 0 {
		t.Fatalf("volume inspect --format json: status %d", status)
	}
	var inspected []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &inspected); err != nil || strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("volume inspect --format json: %q, %v", stdout.String(), err)
	}
	if len(inspected) != 2 || inspected[0]["Name"] != "cache" || inspected[1]["Name"] != "web-data" || inspected[0]["Scope"] != "local" {
		t.Fatalf("volume inspect --format json: %v", inspected)
	}
	// A node of a cluster lists its own volumes that filters match, by
	// its own containers, and asks another node to by the same filters.
	listing, err := b.localVolumes([]string{"dangling=true", "name=data"})
	if err != nil || !reflect.DeepEqual(listing, []clusterVolume{{Name: "web-data", Driver: driver}}) {
		t.Fatalf("local volumes: %v, %v", listing, err)
	}
	if args := remoteVolumeArgs([]string{"dangling=true", "name=-x"}); !reflect.DeepEqual(args, []string{"volume", "ls", "--_local", "--filter=dangling=true", "--filter=name=-x"}) {
		t.Fatalf("remote volume args: %q", args)
	}
	if args := remoteVolumeArgs(nil); !reflect.DeepEqual(args, []string{"volume", "ls", "--_local"}) {
		t.Fatalf("remote volume args: %q", args)
	}
}

// A volume create of a volume that exists already gives that volume, as
// Docker's does, which a script may run each time it runs.
func TestVolumeCreateOfAnExistingVolume(t *testing.T) {
	b := &runtimeBackend{dataRoot: t.TempDir(), stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	var outputs []string
	for i := 0; i < 2; i++ {
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{"volume", "create", "data"}, &stdout, &stderr, b); status != 0 {
			t.Fatalf("volume create %d: status=%d, stderr=%q", i, status, stderr.String())
		}
		outputs = append(outputs, stdout.String())
	}
	if outputs[0] != "data\n" || outputs[1] != "data\n" {
		t.Errorf("volume create outputs=%q, want the name each time", outputs)
	}
	list, err := b.listVolumes()
	if err != nil || len(list) != 1 {
		t.Fatalf("volumes=(%+v, %v), want the one", list, err)
	}
	// Nor is a volume whose ID the name is taken for the one of the name.
	other, err := b.createVolume(list[0].ID)
	if err != nil || other.Name != list[0].ID || other.ID == list[0].ID {
		t.Errorf("volume create of another's ID=(%+v, %v), want a volume of that name", other, err)
	}
}

// A volume rm of a volume that does not exist names it, and goes on to the
// next, as Docker's does; with --force it is removed as it already is.
func TestVolumeRemoveOfAMissingVolume(t *testing.T) {
	root := t.TempDir()
	b := &runtimeBackend{dataRoot: root, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	for _, name := range []string{"kept", "gone"} {
		if _, err := b.createVolume(name); err != nil {
			t.Fatalf("creating volume %s: %v", name, err)
		}
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"volume", "rm", "nosuch", "gone", "other"}, &stdout, &stderr, b); status != 1 {
		t.Errorf("volume rm status=%d, want 1", status)
	}
	if got, want := stdout.String(), "gone\n"; got != want {
		t.Errorf("volume rm stdout=%q, want %q", got, want)
	}
	if got, want := stderr.String(), "ttc: volume \"nosuch\" does not exist\nttc: volume \"other\" does not exist\n"; got != want {
		t.Errorf("volume rm stderr=%q, want %q", got, want)
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"volume", "rm", "-f", "nosuch"}, &stdout, &stderr, b); status != 0 || stdout.String() != "nosuch\n" || stderr.Len() != 0 {
		t.Errorf("volume rm -f of a missing volume: status=%d, stdout=%q, stderr=%q", status, stdout.String(), stderr.String())
	}
	list, err := b.listVolumes()
	if err != nil || len(list) != 1 || list[0].Name != "kept" {
		t.Errorf("volumes left=(%+v, %v), want only kept", list, err)
	}
}

type missingTargetsBackend struct {
	*fakeBackend
	missing  map[string]bool
	removed  []string
	signaled []string
}

func (b *missingTargetsBackend) remove(name string, force, volumes bool) error {
	if b.missing[name] {
		return &ttcbundle.NotFoundError{Identifier: name}
	}
	b.removed = append(b.removed, name)
	return nil
}

func (b *missingTargetsBackend) destroy(target selector, force bool) error {
	if b.missing[target.container] {
		return &ttcbundle.NotFoundError{Identifier: target.container}
	}
	if b.missing[target.String()] {
		return noSuchBranchError{branch: target.branch}
	}
	b.removed = append(b.removed, target.String())
	return nil
}

func (b *missingTargetsBackend) signal(target selector, signal int, all bool) error {
	if b.missing[target.container] {
		return fmt.Errorf("container %q does not exist: %w", target.container, os.ErrNotExist)
	}
	b.signaled = append(b.signaled, target.String())
	return nil
}

// As docker's do, a command of several targets tries every one: a target that
// does not exist neither keeps the others from being acted on nor goes
// unreported, and the command fails.
func TestCommandsOfSeveralTargetsTryEveryTarget(t *testing.T) {
	for _, test := range []struct {
		args []string
		done func(*missingTargetsBackend) []string
		want []string
	}{
		{
			args: []string{"rm", "gone", "b1", "lost", "b2"},
			done: func(b *missingTargetsBackend) []string { return b.removed },
			want: []string{"b1", "b2"},
		},
		{
			args: []string{"rm", "gone@main", "b1@main", "lost@child", "b2@child"},
			done: func(b *missingTargetsBackend) []string { return b.removed },
			want: []string{"b1@main", "b2@child"},
		},
		{
			args: []string{"kill", "gone@main", "b1@main", "lost@main", "b2@main"},
			done: func(b *missingTargetsBackend) []string { return b.signaled },
			want: []string{"b1@main", "b2@main"},
		},
	} {
		b := &missingTargetsBackend{fakeBackend: &fakeBackend{}, missing: map[string]bool{"gone": true, "lost": true}}
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != 1 {
			t.Errorf("%q: status=%d, want 1", test.args, status)
		}
		if got := test.done(b); !slices.Equal(got, test.want) {
			t.Errorf("%q: acted on %q, want %q", test.args, got, test.want)
		}
		if got, want := stdout.String(), strings.Join(test.want, "\n")+"\n"; got != want {
			t.Errorf("%q: stdout=%q, want %q", test.args, got, want)
		}
		for _, name := range []string{"gone", "lost"} {
			if want := fmt.Sprintf("container %q does not exist", name); strings.Count(stderr.String(), want) != 1 {
				t.Errorf("%q: stderr=%q, want one %s", test.args, stderr.String(), want)
			}
		}
	}
}

// As docker rm --force does, rm --force removes what exists of its targets,
// prints them as given, and ignores, without a word, those that do not exist;
// the slashes around a name are not part of it. A target it cannot remove for
// another reason still fails it.
func TestRemoveForceIgnoresMissingTargets(t *testing.T) {
	b := &missingTargetsBackend{fakeBackend: &fakeBackend{}, missing: map[string]bool{"gone": true, "b1@lost": true}}
	var stdout, stderr bytes.Buffer
	args := []string{"rm", "-f", "gone", "/b1/", "gone@main", "b1@lost", "b2@child", "/b2@main"}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Errorf("%q: status=%d, want 0; stderr=%q", args, status, stderr.String())
	}
	if want := []string{"b1", "b2@child", "b2@main"}; !slices.Equal(b.removed, want) {
		t.Errorf("%q: removed %q, want %q", args, b.removed, want)
	}
	if got, want := stdout.String(), "/b1/\nb2@child\nb2@main\n"; got != want {
		t.Errorf("%q: stdout=%q, want %q", args, got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("%q: stderr=%q, want nothing", args, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"rm", "-f", "//"}, &stdout, &stderr, b); status != 1 || !strings.Contains(stderr.String(), "container name cannot be empty") {
		t.Errorf("rm -f //: status=%d, stderr=%q, want an empty name refused", status, stderr.String())
	}
}

func TestPullNormalizesDockerReference(t *testing.T) {
	b := &fakeBackend{pullInfo: ttcimages.Info{
		Reference: "docker.io/library/ubuntu:latest",
		Digest:    "sha256:1234",
		Platform:  "linux/amd64",
		PullStats: &ttcimages.PullStats{DownloadedBytes: 1024, ReusedBytes: 2048},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"pull", "ubuntu"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("pull status=%d, stderr=%q", status, stderr.String())
	}
	if b.pullReference != "docker.io/library/ubuntu:latest" {
		t.Errorf("pull reference=%q", b.pullReference)
	}
	want := "Pulled docker.io/library/ubuntu:latest\nDigest: sha256:1234\nPlatform: linux/amd64\nContent: 1024 bytes downloaded, 2048 bytes reused\n"
	if got := stdout.String(); got != want {
		t.Errorf("pull output=%q, want %q", got, want)
	}
}

func TestImagePullAlias(t *testing.T) {
	b := &fakeBackend{pullInfo: ttcimages.Info{Digest: "sha256:alias"}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"image", "pull", "-q", "alpine:3.20"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("image pull status=%d, stderr=%q", status, stderr.String())
	}
	if b.pullReference != "docker.io/library/alpine:3.20" || stdout.String() != "sha256:alias\n" {
		t.Fatalf("image pull reference=%q output=%q", b.pullReference, stdout.String())
	}
}

func TestPullOptionsAndQuietOutput(t *testing.T) {
	b := &fakeBackend{pullInfo: ttcimages.Info{Digest: "sha256:5678"}}
	var stdout, stderr bytes.Buffer
	args := []string{"pull", "--platform", "linux/arm64", "-q", "example/app:v1"}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("pull status=%d, stderr=%q", status, stderr.String())
	}
	if b.pullReference != "docker.io/example/app:v1" || b.pullPlatform != "linux/arm64" {
		t.Errorf("pull call: reference=%q platform=%q", b.pullReference, b.pullPlatform)
	}
	if got := stdout.String(); got != "sha256:5678\n" {
		t.Errorf("quiet pull output=%q", got)
	}
}

func TestImageLoadUsesDockerCLIAndRestoresEveryTag(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "images.tar")
	if err := os.WriteFile(archive, []byte("archive bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"load", "-i", archive, "--platform", "linux/amd64"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("load status=%d, stderr=%q", status, stderr.String())
	}
	if b.loadedBytes != len("archive bytes") || b.loadedPlatform != "linux/amd64" {
		t.Fatalf("load bytes=%d platform=%q", b.loadedBytes, b.loadedPlatform)
	}
	want := "Loaded image: one:latest\nLoaded image: two:test\n"
	if got := stdout.String(); got != want {
		t.Fatalf("load output=%q, want %q", got, want)
	}
	stdout.Reset()
	if status := runCommand([]string{"image", "load", "-q", "-i", archive}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("image load status=%d, stderr=%q", status, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("quiet image load output=%q", stdout.String())
	}
	if status := runCommand([]string{"image", "import", archive}, &stdout, &stderr, b); status == 0 {
		t.Fatal("legacy image import unexpectedly succeeded")
	}
}

func TestImageSaveUsesDockerCLIAndStreamsArchive(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"save", "--platform", "linux/amd64", "one:latest", "two:test"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("save status=%d, stderr=%q", status, stderr.String())
	}
	if got := stdout.String(); got != "image archive" {
		t.Fatalf("save archive=%q", got)
	}
	if want := []string{"one:latest", "two:test"}; !reflect.DeepEqual(b.savedIdentifiers, want) || b.savedPlatform != "linux/amd64" {
		t.Fatalf("save identifiers=%q platform=%q", b.savedIdentifiers, b.savedPlatform)
	}
	output := filepath.Join(t.TempDir(), "images.tar")
	if status := runCommand([]string{"image", "save", "-o", output, "one:latest"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("image save status=%d, stderr=%q", status, stderr.String())
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "image archive" {
		t.Fatalf("saved file=%q", data)
	}
}

func TestImagesDockerStyleTableAndQuietAliases(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	b := &fakeBackend{imageList: []ImageInfo{
		{
			Reference:    "docker.io/library/busybox:latest",
			Digest:       digest,
			Size:         2_150_000,
			Platform:     "linux/amd64",
			Materialized: true,
			CreatedAt:    time.Now().Add(-2 * time.Hour),
		},
		{
			Reference: "docker.io/library/busybox:stable",
			Digest:    digest,
			Size:      2_150_000,
			Platform:  "linux/amd64",
			CreatedAt: time.Now().Add(-2 * time.Hour),
		},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"images"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("images status=%d, stderr=%q", status, stderr.String())
	}
	for _, want := range []string{"REPOSITORY", "TAG", "IMAGE ID", "PLATFORM", "ROOTFS", "busybox", "latest", "stable", "0123456789ab", "linux/amd64", "2.15MB", "2 hours ago"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("images output %q does not contain %q", stdout.String(), want)
		}
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"image", "ls", "-q"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("image ls -q status=%d, stderr=%q", status, stderr.String())
	}
	// As Docker's, an image is shown for each of its references.
	if got, want := stdout.String(), "0123456789ab\n0123456789ab\n"; got != want {
		t.Errorf("image ls -q=%q, want %q", got, want)
	}
	stdout.Reset()
	if status := runCommand([]string{"images", "-q", "--no-trunc"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("images --no-trunc status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), digest+"\n"+digest+"\n"; got != want {
		t.Errorf("images --no-trunc=%q, want %q", got, want)
	}
}

// Flags may follow operands, as Docker's take them, and "--" ends them but
// as a flag's value.
func TestParseInterspersed(t *testing.T) {
	for _, test := range []struct {
		args     []string
		operands []string
		quiet    bool
		format   string
	}{
		{[]string{"a", "-q", "b"}, []string{"a", "b"}, true, ""},
		{[]string{"a", "--format", "x", "b", "c"}, []string{"a", "b", "c"}, false, "x"},
		{[]string{"--format", "x", "a", "--", "-q", "b"}, []string{"a", "-q", "b"}, false, "x"},
		{[]string{"--", "-q"}, []string{"-q"}, false, ""},
		{[]string{"--format", "--", "a", "-q"}, []string{"a"}, true, "--"},
		{[]string{"-q", "--", "--format", "x"}, []string{"--format", "x"}, true, ""},
		{[]string{"--", "a", "-q"}, []string{"a", "-q"}, false, ""},
		{[]string{"-q", "--", "a", "--format", "x"}, []string{"a", "--format", "x"}, true, ""},
		{[]string{"a", "-", "-q=false"}, []string{"a", "-"}, false, ""},
		{nil, nil, false, ""},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		quiet := fs.Bool("q", false, "")
		format := fs.String("format", "", "")
		operands, err := parseInterspersed(fs, test.args)
		if err != nil || !reflect.DeepEqual(operands, test.operands) || *quiet != test.quiet || *format != test.format {
			t.Errorf("parseInterspersed(%q) = %q, %v with -q=%v, --format=%q; want %q, -q=%v, --format=%q", test.args, operands, err, *quiet, *format, test.operands, test.quiet, test.format)
		}
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseInterspersed(fs, []string{"a", "--nosuch"}); err == nil {
		t.Error("parseInterspersed of an unknown flag after an operand succeeded")
	}
}

// tag names an image by another reference, as Docker's does.
func TestTagNamesAnImage(t *testing.T) {
	for _, test := range []struct {
		args           []string
		status         int
		source, target string
		stderr         string
		err            error
	}{
		{[]string{"tag", "alpine:3.20", "mine:1"}, 0, "alpine:3.20", "mine:1", "", nil},
		{[]string{"image", "tag", "abc123", "mine"}, 0, "abc123", "mine", "", nil},
		{[]string{"tag", "alpine:3.20"}, 1, "", "", "ttc: usage: ttc tag SOURCE_IMAGE[:TAG] TARGET_IMAGE[:TAG]\n", nil},
		{[]string{"tag", "a", "b", "c"}, 1, "", "", "ttc: usage: ttc tag SOURCE_IMAGE[:TAG] TARGET_IMAGE[:TAG]\n", nil},
		{[]string{"tag", "nosuch", "mine"}, 1, "nosuch", "mine", "ttc: image not found: \"nosuch\"\n", fmt.Errorf("%w: %q", ttcimages.ErrNotFound, "nosuch")},
	} {
		b := &fakeBackend{err: test.err}
		var stdout, stderr bytes.Buffer
		status := runCommand(test.args, &stdout, &stderr, b)
		if status != test.status || stdout.Len() != 0 || stderr.String() != test.stderr || b.imageTagSource != test.source || b.imageTagTarget != test.target {
			t.Errorf("%q: status=%d, stdout=%q, stderr=%q, tagged %q as %q; want %d, %q, %q as %q", test.args, status, stdout.String(), stderr.String(), b.imageTagSource, b.imageTagTarget, test.status, test.stderr, test.source, test.target)
		}
	}
}

// images takes Docker's repository to list, --filter and --format.
func TestImagesFiltersAndFormatsAreDockers(t *testing.T) {
	one := "sha256:" + strings.Repeat("a", 64)
	two := "sha256:" + strings.Repeat("b", 64)
	three := "sha256:" + strings.Repeat("c", 64)
	created := time.Date(2026, time.March, 1, 2, 3, 4, 500, time.UTC)
	b := &fakeBackend{imageList: []ImageInfo{
		{Reference: "docker.io/library/img1:1", Digest: one, Size: 2_150_000, CreatedAt: created, Labels: map[string]string{"a": "1"}, Containers: []string{"web"}},
		{Reference: "docker.io/library/img1:2", Digest: one, Size: 2_150_000, CreatedAt: created, Labels: map[string]string{"a": "1"}, Containers: []string{"web"}},
		{Reference: "docker.io/user/img2:latest", Digest: two, Size: 900, CreatedAt: created.Add(time.Hour), Labels: map[string]string{"a": "2", "b": ""}},
		{Reference: "ghcr.io/x/img3@" + three, Digest: three, Size: 900, CreatedAt: created.Add(2 * time.Hour)},
	}}
	images := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		status := runCommand(append([]string{"images"}, args...), &stdout, &stderr, b)
		return status, stdout.String(), stderr.String()
	}
	const names = "{{.Repository}}:{{.Tag}}"
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"img1"}, "img1:1\nimg1:2\n"},
		{[]string{"img1:2"}, "img1:2\n"},
		{[]string{"img*"}, "img1:1\nimg1:2\n"},
		{[]string{"*/img*"}, "user/img2:latest\n"},
		{[]string{"img1:*"}, "img1:1\nimg1:2\n"},
		{[]string{"docker.io/library/img1:1"}, "img1:1\n"},
		{[]string{"docker.io/user/img2"}, "user/img2:latest\n"},
		{[]string{"ghcr.io/x/img3"}, "ghcr.io/x/img3:<none>\n"},
		{[]string{"nosuch"}, ""},
		{[]string{"--filter", "reference=img1:1", "--filter", "reference=user/img2"}, "img1:1\nuser/img2:latest\n"},
		{[]string{"-f", "reference=img1", "img1:1"}, "img1:1\nimg1:2\n"},
		{[]string{"--filter", "dangling=true"}, "ghcr.io/x/img3:<none>\n"},
		{[]string{"--filter", "dangling=0"}, "img1:1\nimg1:2\nuser/img2:latest\n"},
		{[]string{"--filter", "label=a"}, "img1:1\nimg1:2\nuser/img2:latest\n"},
		{[]string{"--filter", "label=a=2"}, "user/img2:latest\n"},
		{[]string{"--filter", "label=a", "--filter", "label=b"}, "user/img2:latest\n"},
		{[]string{"--filter", "label=b="}, "user/img2:latest\n"},
		{[]string{"--filter", "label=a=3"}, ""},
		{[]string{"--filter", "before=user/img2"}, "img1:1\nimg1:2\n"},
		{[]string{"--filter", "since=img1:1"}, "user/img2:latest\nghcr.io/x/img3:<none>\n"},
		{[]string{"--filter", "since=img1:1", "--filter", "before=" + three[7:19]}, "user/img2:latest\n"},
		{[]string{"--filter", "since=user/img2", "--filter", "since=img1:1"}, "ghcr.io/x/img3:<none>\n"},
		{[]string{"--filter", "since=img1:1", "--filter", "since=user/img2"}, "ghcr.io/x/img3:<none>\n"},
		{[]string{"--filter", "before=ghcr.io/x/img3@" + three, "--filter", "before=user/img2"}, "img1:1\nimg1:2\n"},
		{[]string{"--filter", "before=user/img2", "--filter", "before=ghcr.io/x/img3@" + three}, "img1:1\nimg1:2\n"},
		{[]string{"--filter", "until=" + created.Add(90*time.Minute).Format(time.RFC3339), "--filter", "until=" + created.Add(30*time.Minute).Format(time.RFC3339)}, "img1:1\nimg1:2\n"},
		{[]string{"--filter", "until=" + created.Add(30*time.Minute).Format(time.RFC3339), "--filter", "until=" + created.Add(90*time.Minute).Format(time.RFC3339)}, "img1:1\nimg1:2\n"},
		{[]string{"--filter", "until=" + created.Add(30*time.Minute).Format(time.RFC3339)}, "img1:1\nimg1:2\n"},
	} {
		status, stdout, stderr := images(append(test.args, "--format", names)...)
		if status != 0 || stdout != test.want {
			t.Errorf("images %q: status=%d, stdout=%q, stderr=%q; want %q", test.args, status, stdout, stderr, test.want)
		}
	}
	for _, test := range []struct {
		args   []string
		stderr string
	}{
		{[]string{"img1", "img2"}, "ttc: usage: ttc images [--quiet] [--no-trunc] [--filter KEY=VALUE] [--format TEMPLATE] [--json] [REPOSITORY[:TAG]]\n"},
		{[]string{"--filter", "reference=["}, "ttc: invalid images reference filter \"[\": syntax error in pattern\n"},
		{[]string{"--filter", "dangling=maybe"}, "ttc: invalid filter 'dangling=[maybe]'\n"},
		{[]string{"--filter", "nosuch=1"}, "ttc: unsupported images filter \"nosuch\"\n"},
		{[]string{"--filter", "label"}, "ttc: invalid images filter \"label\"; want KEY=VALUE\n"},
		{[]string{"--filter", "before=nosuch"}, "ttc: image not found: \"nosuch\"\n"},
		{[]string{"--filter", "until=later"}, "ttc: invalid images until filter \"later\": must be an RFC3339 timestamp, Unix timestamp, or Go duration\n"},
	} {
		if status, stdout, stderr := images(test.args...); status != 1 || stdout != "" || stderr != test.stderr {
			t.Errorf("images %q: status=%d, stdout=%q, stderr=%q; want 1, \"\", %q", test.args, status, stdout, stderr, test.stderr)
		}
	}
	createdAt := time.Unix(created.Unix(), 0).String()
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--format", "{{.ID}}|{{.Digest}}|{{.Containers}}|{{.CreatedAt}}|{{.Size}}|{{.SharedSize}}|{{.UniqueSize}}", "img1:1"}, "aaaaaaaaaaaa|" + one + "|1|" + createdAt + "|2.15MB|N/A|N/A\n"},
		{[]string{"--no-trunc", "--format", "{{.ID}} {{.Containers}}", "user/img2"}, two + " 0\n"},
		// As Docker's, a digest is <none> to a format that does not name it,
		// and the JSON of a row escapes <, > and & as HTML.
		{[]string{"--format", "{{json .}}", "img1:1"}, `{"Containers":"1","CreatedAt":"` + createdAt + `","CreatedSince":"` + formatImageAge(time.Now(), created) + `","Digest":"\u003cnone\u003e","ID":"aaaaaaaaaaaa","Repository":"img1","SharedSize":"N/A","Size":"2.15MB","Tag":"1","UniqueSize":"N/A"}` + "\n"},
		{[]string{"--format", "json", "img1:1"}, `{"Containers":"1","CreatedAt":"` + createdAt + `","CreatedSince":"` + formatImageAge(time.Now(), created) + `","Digest":"\u003cnone\u003e","ID":"aaaaaaaaaaaa","Repository":"img1","SharedSize":"N/A","Size":"2.15MB","Tag":"1","UniqueSize":"N/A"}` + "\n"},
		{[]string{"--format", `table {{.Repository}}\t{{.Tag}}\t{{.Digest}}`, "img1"}, "REPOSITORY   TAG       DIGEST\nimg1         1         " + one + "\nimg1         2         " + one + "\n"},
		// As Docker's, a format but a table's shows over --quiet.
		{[]string{"-q", "--format", "{{.Tag}}", "img1"}, "1\n2\n"},
		{[]string{"-q", "--format", "table", "img1"}, "aaaaaaaaaaaa\naaaaaaaaaaaa\n"},
		{[]string{"-q", "user/img2"}, "bbbbbbbbbbbb\n"},
	} {
		if status, stdout, stderr := images(test.args...); status != 0 || stdout != test.want {
			t.Errorf("images %q: status=%d, stdout=%q, stderr=%q; want %q", test.args, status, stdout, stderr, test.want)
		}
	}
	// The default table and --json list the images that the filters match.
	if status, stdout, _ := images("img1:2"); status != 0 || strings.Count(stdout, "\n") != 2 || !strings.Contains(stdout, "img1") || strings.Contains(stdout, "img2") {
		t.Errorf("images img1:2: status=%d, stdout=%q", status, stdout)
	}
	status, stdout, _ := images("--json", "--filter", "label=b")
	var listed []ImageInfo
	if err := json.Unmarshal([]byte(stdout), &listed); status != 0 || err != nil || len(listed) != 1 || listed[0].Reference != "docker.io/user/img2:latest" {
		t.Errorf("images --json --filter label=b: status=%d, stdout=%q, %v", status, stdout, err)
	}
}

func TestImageInspectAggregatesAliasesAndTTCState(t *testing.T) {
	digest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	created := time.Date(2026, time.July, 1, 2, 3, 4, 0, time.UTC)
	infos := []ImageInfo{
		{
			Reference:  "docker.io/library/busybox:latest",
			Digest:     digest,
			MediaType:  "application/vnd.oci.image.index.v1+json",
			Size:       1234,
			Platform:   "linux/arm64/v8",
			Containers: []string{"zeta", "alpha"},
			CreatedAt:  created,
			Labels:     map[string]string{"base.label": "kept"},
		},
		{
			Reference:    "docker.io/library/busybox:stable",
			Digest:       digest,
			Platform:     "linux/arm64/v8",
			Materialized: true,
			LocalCache:   &ImageCacheInfo{CompleteFiles: 3, TotalFiles: 5, CompleteBytes: 1024, TotalBytes: 2048},
		},
	}
	got, err := inspectImageFromInventory(infos, "busybox")
	if err != nil {
		t.Fatalf("inspectImageFromInventory: %v", err)
	}
	if got.ID != digest || got.OS != "linux" || got.Architecture != "arm64" || got.Variant != "v8" || !got.Materialized {
		t.Errorf("inspect info=%+v", got)
	}
	if got.LocalCache == nil || got.LocalCache.CompleteBytes != 1024 || got.LocalCache.TotalBytes != 2048 {
		t.Errorf("LocalCache=%+v", got.LocalCache)
	}
	if want := []string{"busybox:latest", "busybox:stable"}; !reflect.DeepEqual(got.RepoTags, want) {
		t.Errorf("RepoTags=%q, want %q", got.RepoTags, want)
	}
	if want := []string{"busybox@" + digest}; !reflect.DeepEqual(got.RepoDigests, want) {
		t.Errorf("RepoDigests=%q, want %q", got.RepoDigests, want)
	}
	if want := []string{"alpha", "zeta"}; !reflect.DeepEqual(got.Containers, want) {
		t.Errorf("Containers=%q, want %q", got.Containers, want)
	}
	if got.Config.Labels["base.label"] != "kept" {
		t.Errorf("Config.Labels=%v", got.Config.Labels)
	}
}

func TestCommitCommandUsesDockerOptions(t *testing.T) {
	digest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	b := &fakeBackend{commitInfo: ttcimages.Info{Digest: digest}}
	var stdout, stderr bytes.Buffer
	args := []string{
		"commit", "--author", "TTC Harness <ttc@example.com>", "--message", "prepared session",
		"--change", "LABEL timetravel.usage=agent-session", "--change", `CMD ["agent","run"]`,
		"--pause=false", "demo@child", "example/session:v1",
	}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("commit status=%d, stderr=%q", status, stderr.String())
	}
	wantChanges := []string{"LABEL timetravel.usage=agent-session", `CMD ["agent","run"]`}
	if b.commitTarget != (selector{container: "demo", branch: "child"}) || b.commitReference != "example/session:v1" ||
		b.commitOptions.Author != "TTC Harness <ttc@example.com>" || b.commitOptions.Message != "prepared session" ||
		b.commitOptions.Pause || !reflect.DeepEqual(b.commitOptions.Changes, wantChanges) {
		t.Fatalf("commit target=%+v reference=%q options=%+v", b.commitTarget, b.commitReference, b.commitOptions)
	}
	if stdout.String() != digest+"\n" {
		t.Fatalf("commit output=%q", stdout.String())
	}
}

func TestCommitRefusesAChangeItCannotApplyFirst(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"commit", "-c", "LABEL a=b", "-c", "NOSUCH x", "demo@main", "img:1"}, &stdout, &stderr, b); status != 1 {
		t.Fatalf("commit status=%d, want 1", status)
	}
	want := `ttc: committing demo@main: applying change "NOSUCH x": unsupported Dockerfile instruction "NOSUCH"` + "\n"
	if stderr.String() != want || b.commitReference != "" {
		t.Errorf("commit stderr=%q, backend reference=%q; want %q before the backend", stderr.String(), b.commitReference, want)
	}
}

func TestCommitErrorsLeaveOutTheClosedExport(t *testing.T) {
	commitErr, exportErr := errors.New("commit failed"), errors.New("export failed")
	for _, test := range []struct {
		commit, export error
		want           string
	}{
		{commit: commitErr, export: io.ErrClosedPipe, want: "commit failed"},
		{commit: commitErr, export: fmt.Errorf("writing layer: %w", io.ErrClosedPipe), want: "commit failed"},
		{commit: commitErr, export: exportErr, want: "commit failed\nexport failed"},
		{export: io.ErrClosedPipe, want: io.ErrClosedPipe.Error()},
		{commit: commitErr, want: "commit failed"},
		{},
	} {
		err := commitErrors(test.commit, test.export)
		if got := fmt.Sprint(err); (err == nil) != (test.want == "") || (err != nil && got != test.want) {
			t.Errorf("commitErrors(%v, %v)=%v, want %q", test.commit, test.export, err, test.want)
		}
	}
}

func TestImageInspectAndRemoveCommandRouting(t *testing.T) {
	digest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	b := &fakeBackend{
		imageInspectInfo: ImageInspectInfo{ID: digest, RepoTags: []string{"alpine:latest"}},
		imageRemoveResult: ImageRemoveResult{
			Untagged: []string{"alpine:latest"},
			Deleted:  digest,
		},
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"image", "inspect", "alpine"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("image inspect status=%d, stderr=%q", status, stderr.String())
	}
	if b.imageInspectID != "alpine" || !strings.Contains(stdout.String(), `"Id": "`+digest+`"`) {
		t.Errorf("image inspect id=%q output=%q", b.imageInspectID, stdout.String())
	}
	stdout.Reset()
	if status := runCommand([]string{"image", "inspect", "alpine", "--format", "{{.Id}}"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("formatted image inspect status=%d, stderr=%q", status, stderr.String())
	}
	if got := stdout.String(); got != digest+"\n" {
		t.Errorf("formatted image inspect output=%q", got)
	}
	stdout.Reset()
	if status := runCommand([]string{"rmi", "--force", "alpine"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("rmi status=%d, stderr=%q", status, stderr.String())
	}
	if b.imageRemoveID != "alpine" || !b.imageRemoveForce {
		t.Errorf("remove call id=%q force=%t", b.imageRemoveID, b.imageRemoveForce)
	}
	want := "Untagged: alpine:latest\nDeleted: " + digest + "\n"
	if got := stdout.String(); got != want {
		t.Errorf("rmi output=%q, want %q", got, want)
	}
}

func TestCommitConfigIsTheContainers(t *testing.T) {
	base := ocispec.ImageConfig{
		Env: []string{"PATH=/default"}, Cmd: []string{"/bin/sh"}, Labels: map[string]string{"base": "kept"},
		Volumes: map[string]struct{}{"/vol": {}}, ExposedPorts: map[string]struct{}{"9000/tcp": {}},
		ArgsEscaped: true,
	}
	run := func(annotations map[string]string, process specs.Process) *specs.Spec {
		return &specs.Spec{Process: &process, Annotations: annotations}
	}
	for _, test := range []struct {
		name      string
		base      ocispec.ImageConfig
		container ttcbundle.ContainerInfo
		spec      *specs.Spec
		want      ocispec.ImageConfig
	}{{
		name: "run with options",
		base: base,
		container: ttcbundle.ContainerInfo{
			StopSignal: "SIGUSR1",
			Volumes: []ttcbundle.ManagedVolume{
				{Name: "anon-1", Destination: "/data", Anonymous: true}, {Name: "named", Destination: "/nv"},
			},
			PublishedPorts: []ttcbundle.PortBinding{
				{HostPort: 8080, ContainerPort: 80, Protocol: "tcp", BranchID: "main"},
				{HostPort: 5353, ContainerPort: 53, Protocol: "udp", BranchID: "main"},
				{HostPort: 8081, ContainerPort: 81, Protocol: "tcp", BranchID: "f1"},
			},
		},
		spec: run(map[string]string{
			"dev.timetravelcontainer.config.user":       "123:45",
			"dev.timetravelcontainer.config.entrypoint": "null",
			"dev.timetravelcontainer.config.cmd":        `["sh","-c","sleep 1"]`,
			"dev.timetravelcontainer.config.labels":     `{"team":"x"}`,
			ttcbundle.ConfigWorkdirAnnotation:           "/srv",
			ttcbundle.ConfigStopSignalAnnotation:        "SIGUSR1",
			ttcbundle.ConfigExposedPortsAnnotation:      `{"9000/tcp":{}}`,
			ttcbundle.DaemonEnvAnnotation:               `["HOSTNAME"]`,
		}, specs.Process{
			User: specs.User{UID: 123, GID: 45}, Args: []string{"sh", "-c", "sleep 1"}, Cwd: "/srv",
			Env: []string{"PATH=/usr/bin:/bin", "HOSTNAME=box", "A=1"},
		}),
		want: ocispec.ImageConfig{
			User: "123:45", Env: []string{"PATH=/usr/bin:/bin", "A=1"}, Cmd: []string{"sh", "-c", "sleep 1"},
			WorkingDir: "/srv", Labels: map[string]string{"team": "x"}, StopSignal: "SIGUSR1",
			Volumes:      map[string]struct{}{"/vol": {}, "/data": {}},
			ExposedPorts: map[string]struct{}{"9000/tcp": {}, "80/tcp": {}, "53/udp": {}},
			ArgsEscaped:  true,
		},
	}, {
		name:      "run of the image as it is",
		base:      ocispec.ImageConfig{Env: []string{"PATH=/default"}, Cmd: []string{"sleep", "1"}},
		container: ttcbundle.ContainerInfo{StopSignal: ttcbundle.DefaultStopSignal},
		spec: run(map[string]string{
			"dev.timetravelcontainer.config.user":       "",
			"dev.timetravelcontainer.config.entrypoint": "null",
			"dev.timetravelcontainer.config.cmd":        `["sleep","1"]`,
			"dev.timetravelcontainer.config.labels":     `{}`,
			ttcbundle.ConfigWorkdirAnnotation:           "",
			ttcbundle.ConfigStopSignalAnnotation:        "",
			ttcbundle.ConfigExposedPortsAnnotation:      "null",
		}, specs.Process{Args: []string{"sleep", "1"}, Cwd: "/", Env: []string{"PATH=/default"}}),
		want: ocispec.ImageConfig{
			Env: []string{"PATH=/default"}, Cmd: []string{"sleep", "1"}, Labels: map[string]string{},
		},
	}, {
		name: "run in / with SIGTERM over the image's own",
		base: ocispec.ImageConfig{
			Entrypoint: []string{"sh", "-c"}, Cmd: []string{"exec sleep 1"}, WorkingDir: "/work", StopSignal: "SIGINT",
		},
		container: ttcbundle.ContainerInfo{StopSignal: "SIGTERM"},
		spec: run(map[string]string{
			"dev.timetravelcontainer.config.user":       "7:8",
			"dev.timetravelcontainer.config.entrypoint": `["sh","-c"]`,
			"dev.timetravelcontainer.config.cmd":        `["exec sleep 2"]`,
			"dev.timetravelcontainer.config.labels":     `{}`,
			ttcbundle.ConfigWorkdirAnnotation:           "/",
			ttcbundle.ConfigStopSignalAnnotation:        "SIGTERM",
		}, specs.Process{User: specs.User{UID: 7, GID: 8}, Args: []string{"sh", "-c", "exec sleep 2"}, Cwd: "/"}),
		want: ocispec.ImageConfig{
			User: "7:8", Entrypoint: []string{"sh", "-c"}, Cmd: []string{"exec sleep 2"}, WorkingDir: "/", StopSignal: "SIGTERM",
			Labels: map[string]string{},
		},
	}, {
		name: "container from before its run's working directory, stop signal and image's ports were kept",
		base: ocispec.ImageConfig{Cmd: []string{"x"}, ExposedPorts: map[string]struct{}{"9000/tcp": {}}},
		container: ttcbundle.ContainerInfo{
			StopSignal:     "SIGTERM",
			PublishedPorts: []ttcbundle.PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp", BranchID: "main"}},
		},
		spec: run(map[string]string{
			"dev.timetravelcontainer.config.user":       "",
			"dev.timetravelcontainer.config.entrypoint": "null",
			"dev.timetravelcontainer.config.cmd":        `["y"]`,
			"dev.timetravelcontainer.config.labels":     `{"a":"b"}`,
		}, specs.Process{Args: []string{"y"}, Cwd: "/srv"}),
		want: ocispec.ImageConfig{
			Cmd: []string{"y"}, WorkingDir: "/srv", StopSignal: "SIGTERM", Labels: map[string]string{"a": "b"},
			ExposedPorts: map[string]struct{}{"9000/tcp": {}, "80/tcp": {}},
		},
	}, {
		name: "no spec",
		base: base,
		want: base,
	}} {
		t.Run(test.name, func(t *testing.T) {
			if got := commitConfig(test.base, test.container, test.spec); !reflect.DeepEqual(got, test.want) {
				t.Errorf("commitConfig=%+v, want %+v", got, test.want)
			}
		})
	}
	// The image's own configuration is left as it was.
	if len(base.Volumes) != 1 || len(base.ExposedPorts) != 1 {
		t.Errorf("base changed: %+v", base)
	}
}

// Inspect shows a container's configuration as Docker's Config has it: what
// its run or its image set, the anonymous volumes it mounts, and the ports
// that its image exposes and it publishes.
func TestInspectConfigIsDockers(t *testing.T) {
	container := ttcbundle.ContainerInfo{
		Name: "web", StopSignal: ttcbundle.DefaultStopSignal,
		Volumes: []ttcbundle.ManagedVolume{
			{Name: "anon-1", Destination: "/vol", Anonymous: true}, {Name: "named", Destination: "/nv"},
		},
		PublishedPorts: []ttcbundle.PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp", BranchID: "main"}},
	}
	spec := &specs.Spec{
		Process: &specs.Process{Args: []string{"sleep", "1"}, Cwd: "/", Env: []string{"PATH=/default"}},
		Annotations: map[string]string{
			"dev.timetravelcontainer.config.user":       "",
			"dev.timetravelcontainer.config.entrypoint": "null",
			"dev.timetravelcontainer.config.cmd":        `["sleep","1"]`,
			"dev.timetravelcontainer.config.labels":     `{}`,
			ttcbundle.ConfigWorkdirAnnotation:           "",
			ttcbundle.ConfigStopSignalAnnotation:        "",
			ttcbundle.ConfigExposedPortsAnnotation:      `{"9000/tcp":{}}`,
		},
	}
	info := buildInspectInfo(container, spec, nil, "")
	var stdout bytes.Buffer
	format := "{{json .Config.User}} {{json .Config.WorkingDir}} {{json .Config.StopSignal}} {{json .Config.Volumes}} " +
		"{{json .Config.ExposedPorts}} {{json .Config.Entrypoint}} {{json .Config.Cmd}} {{json .Config.Labels}}"
	if err := writeInspectFormat(&stdout, []InspectInfo{info}, format); err != nil {
		t.Fatalf("writeInspectFormat: %v", err)
	}
	want := `"" "" "" {"/vol":{}} {"80/tcp":{},"9000/tcp":{}} null ["sleep","1"] {}` + "\n"
	if got := stdout.String(); got != want {
		t.Errorf("inspect=%s, want %s", got, want)
	}
	// Its JSON leaves the stop signal and the exposed ports out when unset,
	// as Docker's does.
	info = buildInspectInfo(ttcbundle.ContainerInfo{Name: "bare"}, spec, nil, "")
	info.Config.ExposedPorts = nil
	data, err := json.Marshal(info.Config)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(data), "StopSignal") || strings.Contains(string(data), "ExposedPorts") || !strings.Contains(string(data), `"Volumes":null`) {
		t.Errorf("inspect JSON Config=%s", data)
	}
}

// Inspect writes JSON as Docker's does: indented by four spaces, as one
// compact array for --format json, and with <, > and & as they are.
func TestInspectJSONIsDockers(t *testing.T) {
	command := []string{"sh", "-c", "a > b && c"}
	b := &fakeBackend{
		inspectInfo:      InspectInfo{ID: "abc", Config: InspectConfig{Cmd: command}},
		imageInspectInfo: ImageInspectInfo{ID: "sha256:abc", Config: ImageInspectConfig{Cmd: command}},
	}
	for _, test := range []struct {
		args []string
		want func(string) bool
	}{
		{args: []string{"inspect", "demo"}, want: func(out string) bool {
			return strings.HasPrefix(out, "[\n    {\n        \"Id\": \"abc\",\n") && strings.Contains(out, `"a > b && c"`)
		}},
		{args: []string{"inspect", "--format", "json", "demo", "demo"}, want: func(out string) bool {
			return strings.HasPrefix(out, `[{"Id":"abc",`) && strings.Count(out, "\n") == 1 &&
				strings.Count(out, `"Id":"abc"`) == 2 && strings.Contains(out, `"a > b && c"`)
		}},
		{args: []string{"inspect", "-f", "{{json .Config.Cmd}}", "demo"}, want: func(out string) bool {
			return out == `["sh","-c","a > b && c"]`+"\n"
		}},
		{args: []string{"image", "inspect", "alpine"}, want: func(out string) bool {
			return strings.HasPrefix(out, "[\n    {\n        \"Id\": \"sha256:abc\",\n") && strings.Contains(out, `"a > b && c"`)
		}},
		{args: []string{"image", "inspect", "--format", "json", "alpine"}, want: func(out string) bool {
			return strings.HasPrefix(out, `[{"Id":"sha256:abc",`) && strings.Count(out, "\n") == 1 && strings.Contains(out, `"a > b && c"`)
		}},
		{args: []string{"image", "inspect", "-f", "{{json .Config.Cmd}}", "alpine"}, want: func(out string) bool {
			return out == `["sh","-c","a > b && c"]`+"\n"
		}},
	} {
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%q status=%d, stderr=%q", test.args, status, stderr.String())
		}
		if !test.want(stdout.String()) {
			t.Errorf("%q output=%q", test.args, stdout.String())
		}
	}
}

func TestImageInspectShowsTheImageConfig(t *testing.T) {
	info := ImageInspectInfo{
		ID:      "sha256:" + strings.Repeat("c", 64),
		Comment: "stale",
		Config:  ImageInspectConfig{Labels: map[string]string{"stale": "label"}},
	}
	info.withConfig(ocispec.Image{
		Author: "someone",
		Config: ocispec.ImageConfig{
			User:         "123:45",
			ExposedPorts: map[string]struct{}{"80/tcp": {}},
			Env:          []string{"A=1"},
			Cmd:          []string{"sh", "-c", "sleep 1"},
			Volumes:      map[string]struct{}{"/data": {}},
			WorkingDir:   "/srv",
			Labels:       map[string]string{"team": "x"},
			StopSignal:   "SIGUSR1",
		},
		History: []ocispec.History{{Comment: "base"}, {Comment: "hello"}},
	})
	bare := ImageInspectInfo{ID: "sha256:" + strings.Repeat("d", 64), Comment: "stale"}
	bare.withConfig(ocispec.Image{})

	// Fields that the JSON leaves out read empty, as Docker's typed ones do.
	format := "{{.Config.User}}|{{json .Config.Cmd}}|{{.Config.Entrypoint}}|{{json .Config.Entrypoint}}|" +
		"{{.Comment}}|{{.Author}}|{{.Config.Labels}}|{{.Config.WorkingDir}}|{{.Config.Volumes}}|" +
		"{{.Config.ExposedPorts}}|{{.Config.Env}}|{{.Config.StopSignal}}|{{.Id}}"
	var stdout bytes.Buffer
	if err := writeImageInspectFormat(&stdout, []ImageInspectInfo{info, bare}, format); err != nil {
		t.Fatalf("writeImageInspectFormat: %v", err)
	}
	want := `123:45|["sh","-c","sleep 1"]|[]|null|hello|someone|map[team:x]|/srv|map[/data:{}]|` +
		`map[80/tcp:{}]|[A=1]|SIGUSR1|` + info.ID + "\n" +
		`|null|[]|null|||map[]||map[]|map[]|[]||` + bare.ID + "\n"
	if got := stdout.String(); got != want {
		t.Errorf("formatted image inspect=\n%s\nwant\n%s", got, want)
	}

	// The JSON leaves them out, as Docker's does.
	data, err := json.Marshal([]ImageInspectInfo{info, bare})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	wantConfig := map[string]any{
		"User": "123:45", "ExposedPorts": map[string]any{"80/tcp": map[string]any{}},
		"Env": []any{"A=1"}, "Cmd": []any{"sh", "-c", "sleep 1"},
		"Volumes": map[string]any{"/data": map[string]any{}}, "WorkingDir": "/srv",
		"Labels": map[string]any{"team": "x"}, "StopSignal": "SIGUSR1",
	}
	if got := decoded[0]["Config"]; !reflect.DeepEqual(got, wantConfig) {
		t.Errorf("JSON Config=%v, want %v", got, wantConfig)
	}
	if decoded[0]["Author"] != "someone" || decoded[0]["Comment"] != "hello" {
		t.Errorf("JSON Author=%v Comment=%v", decoded[0]["Author"], decoded[0]["Comment"])
	}
	if _, ok := decoded[1]["Author"]; ok || decoded[1]["Comment"] != "" || !reflect.DeepEqual(decoded[1]["Config"], map[string]any{}) {
		t.Errorf("JSON of an image without a configuration: %s", data)
	}
}

func TestValidateImageRemovalRequiresForceWhenInUse(t *testing.T) {
	digest := "sha256:abcd"
	users := []string{"alpha", "zeta"}
	if err := validateImageRemoval(digest, users, false); err == nil || !strings.Contains(err.Error(), "alpha, zeta") {
		t.Fatalf("validateImageRemoval without force=%v, want named conflict", err)
	}
	if err := validateImageRemoval(digest, users, true); err != nil {
		t.Errorf("validateImageRemoval with force: %v", err)
	}
	if err := validateImageRemoval(digest, nil, false); err != nil {
		t.Errorf("validateImageRemoval unused: %v", err)
	}
}

func TestRunParsesDockerStyleOptions(t *testing.T) {
	containerID := strings.Repeat("a", 64)
	b := &fakeBackend{containerID: containerID}
	var stdout, stderr bytes.Buffer
	args := []string{"run", "--name", "demo", "-dit", "--rm", "--read-only", "--stop-signal", "SIGUSR2", "--stop-timeout", "7", "--pids-limit", "23", "-m", "128m", "--cpus", "1.5", "--cpu-shares", "512", "--shm-size", "32m", "--group-add", "wheel", "--group-add", "4242", "--cap-add", "sys_admin", "--cap-drop", "cap_net_raw", "--ulimit", "nofile=64:128", "--ulimit", "core=0", "--pull", "never", "--network", "host", "--waive-live-fork", "--no-syscall-patching", "-e", "A=1", "--label", "suite=fast", "--workdir", "/work", "--user", "123:456", "-h", "demo-host", "--entrypoint", "/entry", "--log-driver", "json-file", "--log-opt", "max-size=1.5m", "--log-opt", "max-file=4", "--log-opt", "env=A", "--log-opt", "labels=suite", "-v", "/host/a:/host-data:ro", "--mount", "type=bind,src=/host/b,dst=/config,readonly,immutable-source", "--tmpfs", "/scratch:mode=0700,size=1m", "--mount", "type=tmpfs,target=/worktmp,tmpfs-size=2097152,tmpfs-mode=0750", "--mount", "type=proc,target=/alt-proc,readonly", "--mount", "type=sysfs,target=/alt-sys", "busybox:1.36", "echo", "ok"}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("run status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), containerID+"\n"; got != want {
		t.Errorf("run output=%q, want %q", got, want)
	}
	if b.runRequest.name != "demo" || b.runRequest.reference != "busybox:1.36" || !b.runRequest.detach || !b.runRequest.interactive || !b.runRequest.terminal || !b.runRequest.autoRemove || !b.runRequest.readonlyRootfs || b.runRequest.cwd != "/work" || b.runRequest.user != "123:456" || b.runRequest.hostname != "demo-host" || b.runRequest.networkMode != "host" || b.runRequest.liveForkEligible || b.runRequest.liveForkWaiver == "" || b.runRequest.pullPolicy != "never" || b.runRequest.stopSignal != "SIGUSR2" || b.runRequest.stopTimeout != 7 {
		t.Errorf("run request=%+v", b.runRequest)
	}
	if !b.runRequest.noSyscallPatching {
		t.Error("run --no-syscall-patching asked for syscall patching")
	}
	if b.runRequest.pidsLimit == nil || *b.runRequest.pidsLimit != 23 {
		t.Errorf("pids limit=%v, want 23", b.runRequest.pidsLimit)
	}
	if b.runRequest.memoryLimit == nil || *b.runRequest.memoryLimit != 128*1024*1024 {
		t.Errorf("memory limit=%v, want 128 MiB", b.runRequest.memoryLimit)
	}
	if b.runRequest.nanoCPUs == nil || *b.runRequest.nanoCPUs != 1_500_000_000 {
		t.Errorf("NanoCPUs=%v, want 1500000000", b.runRequest.nanoCPUs)
	}
	if b.runRequest.cpuShares == nil || *b.runRequest.cpuShares != 512 {
		t.Errorf("CPU shares=%v, want 512", b.runRequest.cpuShares)
	}
	if got, want := b.runRequest.shmSize, int64(32*1024*1024); got != want {
		t.Errorf("shared memory size=%d, want %d", got, want)
	}
	if got, want := b.runRequest.groupAdd, []string{"wheel", "4242"}; !reflect.DeepEqual(got, want) {
		t.Errorf("group add=%q, want %q", got, want)
	}
	if got, want := b.runRequest.capAdd, []string{"SYS_ADMIN"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cap add=%q, want %q", got, want)
	}
	if got, want := b.runRequest.capDrop, []string{"NET_RAW"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cap drop=%q, want %q", got, want)
	}
	wantUlimits := []ttcbundle.Ulimit{{Name: "core", Soft: 0, Hard: 0}, {Name: "nofile", Soft: 64, Hard: 128}}
	if !reflect.DeepEqual(b.runRequest.ulimits, wantUlimits) {
		t.Errorf("ulimits=%+v, want %+v", b.runRequest.ulimits, wantUlimits)
	}
	if got, want := strings.Join(b.runRequest.args, " "), "echo ok"; got != want {
		t.Errorf("run args=%q, want %q", got, want)
	}
	if got, want := strings.Join(b.runRequest.entrypoint, " "), "/entry"; got != want {
		t.Errorf("entrypoint=%q, want %q", got, want)
	}
	wantMounts := []ttcbundle.HostMount{
		{Source: "/host/a", Destination: "/host-data", Readonly: true},
		{Source: "/host/b", Destination: "/config", Readonly: true, ImmutableSource: true},
	}
	if !reflect.DeepEqual(b.runRequest.hostMounts, wantMounts) {
		t.Errorf("host mounts=%+v, want %+v", b.runRequest.hostMounts, wantMounts)
	}
	wantFilesystems := []ttcbundle.FilesystemMount{
		{Type: "tmpfs", Destination: "/scratch", Options: []string{"rw", "nosuid", "nodev", "noexec", "mode=0700", "size=1m"}, HostConfig: true, InspectOptions: "mode=0700,size=1m"},
		{Type: "tmpfs", Destination: "/worktmp", Options: []string{"rw", "nosuid", "nodev", "noexec", "size=2097152", "mode=0750"}},
		{Type: "proc", Destination: "/alt-proc", Readonly: true, Options: []string{"ro", "nosuid", "nodev", "noexec"}},
		{Type: "sysfs", Destination: "/alt-sys", Readonly: true, Options: []string{"ro", "nosuid", "nodev", "noexec"}},
	}
	if !reflect.DeepEqual(b.runRequest.filesystemMounts, wantFilesystems) {
		t.Errorf("filesystem mounts=%+v, want %+v", b.runRequest.filesystemMounts, wantFilesystems)
	}
	if b.runRequest.logDriver != "json-file" {
		t.Errorf("log driver=%q, want json-file", b.runRequest.logDriver)
	}
	if got, want := b.runRequest.logOptions, map[string]string{"env": "A", "labels": "suite"}; !reflect.DeepEqual(got, want) {
		t.Errorf("log options=%q, want %q", got, want)
	}
	if b.runRequest.consoleLogMaxBytes != 1572864 || b.runRequest.consoleLogMaxFiles != 4 {
		t.Errorf("log retention=(%d, %d), want (1572864, 4)", b.runRequest.consoleLogMaxBytes, b.runRequest.consoleLogMaxFiles)
	}
}

func TestRunAndCreateParseTimeTravelNetworking(t *testing.T) {
	wantPorts := []ttcbundle.PortBinding{
		{HostIP: "0.0.0.0", HostPort: 8080, ContainerPort: 80, Protocol: "tcp", BranchID: "main"},
		{HostIP: "127.0.0.1", HostPort: 8443, ContainerPort: 443, Protocol: "tcp", BranchID: "main"},
	}
	for _, command := range []string{"run", "create"} {
		t.Run(command, func(t *testing.T) {
			backend := &fakeBackend{containerID: "demo"}
			var stdout, stderr bytes.Buffer
			args := []string{command, "--network=ttc", "--nat", "--ip", "192.0.2.44", "--mac-address", "02:aa:bb:cc:dd:ee", "--interface-name", "eth1", "-p", "8080:80", "--publish", "127.0.0.1:8443:443/tcp", "busybox"}
			if status := runCommand(args, &stdout, &stderr, backend); status != 0 {
				t.Fatalf("status=%d, stderr=%q", status, stderr.String())
			}
			if backend.runRequest.networkMode != "ttc" || !backend.runRequest.networkNAT {
				t.Errorf("network request=%+v", backend.runRequest)
			}
			if backend.runRequest.networkIP != "192.0.2.44" || backend.runRequest.networkMAC != "02:aa:bb:cc:dd:ee" {
				t.Errorf("virtual NIC=(%q, %q), want custom IP and MAC", backend.runRequest.networkIP, backend.runRequest.networkMAC)
			}
			if got := backend.runRequest.networkInterface; got != "eth1" {
				t.Errorf("virtual NIC name=%q, want eth1", got)
			}
			if !reflect.DeepEqual(backend.runRequest.publishedPorts, wantPorts) {
				t.Errorf("published ports=%+v, want %+v", backend.runRequest.publishedPorts, wantPorts)
			}
		})
	}
}

func TestImageProgressIsHumanReadable(t *testing.T) {
	var output bytes.Buffer
	progress := newImageProgress(&output)
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressResolving})
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressDownloading, Total: 1000})
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressDownloading, Current: 500, Total: 1000})
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressDownloadDone, Current: 1000, Total: 1000})
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressExtracting, Total: 1000, Index: 1, Count: 2})
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressExtracted, Current: 1000, Total: 1000, Index: 1, Count: 2})
	for _, want := range []string{"Resolving image metadata", "Pulling fs layer", "Downloading 500B / 1kB (50%)", "Download complete", "Extracting layer 1/2", "Pull complete"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("progress output %q does not contain %q", output.String(), want)
		}
	}
}

func TestImageProgressRepaintsOneTerminalLinePerLayer(t *testing.T) {
	var output bytes.Buffer
	progress := newImageProgressWithTerminal(&output, true, 80)
	first := ttcimages.ProgressEvent{Phase: ttcimages.ProgressDownloading, Total: 10 << 20}
	first.Descriptor.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	second := ttcimages.ProgressEvent{Phase: ttcimages.ProgressDownloading, Total: 20 << 20}
	second.Descriptor.Digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	progress(ttcimages.ProgressEvent{Phase: ttcimages.ProgressResolving})
	progress(first)
	progress(second)
	first.Current = 5 << 20
	progress(first)
	first.Phase = ttcimages.ProgressDownloadDone
	first.Current = first.Total
	progress(first)
	second.Phase = ttcimages.ProgressAlreadyExists
	second.Current = second.Total
	progress(second)
	first.Phase = ttcimages.ProgressExtracting
	first.Current = 4 << 20
	first.Index = 1
	first.Count = 2
	progress(first)
	first.Phase = ttcimages.ProgressExtracted
	first.Current = first.Total
	progress(first)

	got := output.String()
	for _, want := range []string{
		"Resolving image metadata\n",
		"\x1b[1A",
		"\x1b[2A",
		"\r\x1b[2Kaaaaaaaaaaaa: Downloading",
		"bbbbbbbbbbbb: Already exists",
		"Extracting 1/2",
		"aaaaaaaaaaaa: Pull complete",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("interactive progress output %q does not contain %q", got, want)
		}
	}
}

func TestTimeTravelNetworkingRejectsInvalidCombinations(t *testing.T) {
	tests := [][]string{
		{"run", "--nat", "busybox"},
		{"run", "--ip", "192.0.2.44", "busybox"},
		{"create", "--network=ttc", "--ip", "192.0.2.2", "busybox"},
		{"create", "--network=ttc", "--mac-address", "01:00:5e:00:00:01", "busybox"},
		{"run", "--interface-name", "eth1", "busybox"},
		{"create", "--network=ttc", "--interface-name", "lo", "busybox"},
		{"create", "--network=ttc", "--interface-name", "eth/1", "busybox"},
		{"create", "--network=ttc", "--interface-name", "0123456789abcdef", "busybox"},
		{"run", "-p", "8080:80", "busybox"},
		{"create", "--network=ttc", "-p", "8080:80/udp", "busybox"},
		{"create", "--network=ttc", "-p", "not-a-port", "busybox"},
		{"create", "--network=ttc", "-p", "127.0.0.1:8080:80", "-p", "127.0.0.1:8080:81", "busybox"},
	}
	for _, args := range tests {
		backend := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, backend); status != 125 {
			t.Errorf("runCommand(%q) status=%d, want 125", args, status)
		}
		if backend.runRequest.reference != "" {
			t.Errorf("runCommand(%q) reached backend", args)
		}
	}
}

func TestParseTmpfsMountDockerOptions(t *testing.T) {
	const value = "/data:ro,suid,dev,noexec,sync,dirsync,noatime,nodiratime,size=64m,mode=1770,uid=123,gid=456,nr_inodes=400k,nr_blocks=1024"
	got, err := parseTmpfsMount(value)
	if err != nil {
		t.Fatalf("parseTmpfsMount: %v", err)
	}
	want := ttcbundle.FilesystemMount{
		Type: "tmpfs", Destination: "/data", Readonly: true,
		Options:    []string{"ro", "suid", "dev", "noexec", "sync", "dirsync", "noatime", "nodiratime", "size=64m", "mode=1770", "uid=123", "gid=456", "nr_inodes=400k", "nr_blocks=1024"},
		HostConfig: true, InspectOptions: strings.TrimPrefix(value, "/data:"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mount=%+v, want %+v", got, want)
	}
	lastWins, err := parseTmpfsMount("/data:ro,rw")
	if err != nil {
		t.Fatalf("last access mode: %v", err)
	}
	if lastWins.Readonly || !reflect.DeepEqual(lastWins.Options, []string{"rw", "nosuid", "nodev", "noexec"}) {
		t.Errorf("last access mode did not win: %+v", lastWins)
	}
}

// TestTmpfsMountsHaveDockersDefaults checks that a tmpfs mount, of --tmpfs or
// of --mount, is nosuid, nodev and noexec unless its options say suid, dev or
// exec, as Docker's daemon makes one.
func TestTmpfsMountsHaveDockersDefaults(t *testing.T) {
	for _, test := range []struct {
		flag, value string
		want        []string
	}{
		{"--tmpfs", "/t", []string{"rw", "nosuid", "nodev", "noexec"}},
		{"--tmpfs", "/t:ro", []string{"ro", "nosuid", "nodev", "noexec"}},
		{"--tmpfs", "/t:exec", []string{"rw", "nosuid", "nodev", "exec"}},
		{"--tmpfs", "/t:exec,suid", []string{"rw", "nodev", "exec", "suid"}},
		{"--tmpfs", "/t:dev,size=1m", []string{"rw", "nosuid", "noexec", "dev", "size=1m"}},
		{"--tmpfs", "/t:noexec,nosuid,nodev", []string{"rw", "noexec", "nosuid", "nodev"}},
		{"--mount", "type=tmpfs,dst=/t", []string{"rw", "nosuid", "nodev", "noexec"}},
		{"--mount", "type=tmpfs,dst=/t,tmpfs-size=1024,tmpfs-mode=700", []string{"rw", "nosuid", "nodev", "noexec", "size=1024", "mode=0700"}},
	} {
		var request mountRequests
		var err error
		if test.flag == "--tmpfs" {
			request, err = parseMountRequests(nil, nil, []string{test.value})
		} else {
			request, err = parseMountRequests(nil, []string{test.value}, nil)
		}
		if err != nil {
			t.Errorf("%s %s: %v", test.flag, test.value, err)
			continue
		}
		if len(request.filesystem) != 1 || !reflect.DeepEqual(request.filesystem[0].Options, test.want) {
			t.Errorf("%s %s: mounts %+v, want options %q", test.flag, test.value, request.filesystem, test.want)
		}
	}
}

func TestRunAndCreateLoadEnvironmentAndLabels(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "container.env")
	const absent = "TTC_TEST_ABSENT_ENV_7281"
	if _, ok := os.LookupEnv(absent); ok {
		t.Fatalf("test environment unexpectedly contains %s", absent)
	}
	if err := os.WriteFile(envFile, []byte("# from a file\nFROM_FILE=file\nHOST_IMPORT\n"+absent+"\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	labelFile := filepath.Join(dir, "container.labels")
	if err := os.WriteFile(labelFile, []byte("# metadata\nsuite=file\nfile-only=value\nempty\nHOST_IMPORT\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_IMPORT", "host-value")
	t.Setenv("DIRECT_IMPORT", "direct-host")

	for _, command := range []string{"run", "create"} {
		t.Run(command, func(t *testing.T) {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			args := []string{
				command,
				"--env-file", envFile,
				"--env", "FROM_FILE=direct",
				"-e", "DIRECT=value",
				"-e", "DIRECT_IMPORT",
				"-e", absent,
				"--label-file", labelFile,
				"--label", "suite=direct",
				"-l", "direct-only=value",
				"--name", "demo",
				"--pids-limit", "17",
				"--memory", "64m",
				"--cpu-period", "200000",
				"--cpu-quota", "-1",
				"--ulimit", "stack=8388608",
				"--group-add", "4242",
				"--cap-add", "chown",
				"--cap-drop", "all",
				"--add-host", "db:192.0.2.10",
				"--add-host", "v6=[2001:0db8::10]",
				"--dns", "203.0.113.53",
				"--dns", "2001:0db8::53",
				"--dns-search", "example.test",
				"--dns-option", "ndots:2",
				"--dns-opt", "rotate",
				"busybox:1.36",
			}
			if status := runCommand(args, &stdout, &stderr, b); status != 0 {
				t.Fatalf("%s status=%d, stderr=%q", command, status, stderr.String())
			}
			// ttcd fills no variable from its own environment, which
			// need not be the client's: a variable or a label that a
			// file names without a value is left out, as Docker's CLI
			// leaves it out, and an option's is kept, to unset the
			// image's.
			wantEnv := []string{
				"FROM_FILE=file",
				"FROM_FILE=direct",
				"DIRECT=value",
				"DIRECT_IMPORT",
				absent,
			}
			if !reflect.DeepEqual(b.runRequest.env, wantEnv) {
				t.Errorf("environment=%q, want %q", b.runRequest.env, wantEnv)
			}
			wantLabels := map[string]string{
				"suite":       "direct",
				"file-only":   "value",
				"direct-only": "value",
			}
			if !reflect.DeepEqual(b.runRequest.labels, wantLabels) {
				t.Errorf("labels=%q, want %q", b.runRequest.labels, wantLabels)
			}
			if b.runRequest.pidsLimit == nil || *b.runRequest.pidsLimit != 17 {
				t.Errorf("pids limit=%v, want 17", b.runRequest.pidsLimit)
			}
			if b.runRequest.memoryLimit == nil || *b.runRequest.memoryLimit != 64*1024*1024 {
				t.Errorf("memory limit=%v, want 64 MiB", b.runRequest.memoryLimit)
			}
			if b.runRequest.cpuPeriod == nil || *b.runRequest.cpuPeriod != 200000 || b.runRequest.cpuQuota == nil || *b.runRequest.cpuQuota != -1 {
				t.Errorf("CPU period/quota=(%v, %v), want (200000, -1)", b.runRequest.cpuPeriod, b.runRequest.cpuQuota)
			}
			if got, want := b.runRequest.groupAdd, []string{"4242"}; !reflect.DeepEqual(got, want) {
				t.Errorf("group add=%q, want %q", got, want)
			}
			if got, want := b.runRequest.capAdd, []string{"CHOWN"}; !reflect.DeepEqual(got, want) {
				t.Errorf("cap add=%q, want %q", got, want)
			}
			if got, want := b.runRequest.capDrop, []string{"ALL"}; !reflect.DeepEqual(got, want) {
				t.Errorf("cap drop=%q, want %q", got, want)
			}
			if got, want := b.runRequest.extraHosts, []string{"db:192.0.2.10", "v6:2001:db8::10"}; !reflect.DeepEqual(got, want) {
				t.Errorf("extra hosts=%q, want %q", got, want)
			}
			if got, want := b.runRequest.dns, []string{"203.0.113.53", "2001:db8::53"}; !reflect.DeepEqual(got, want) {
				t.Errorf("DNS=%q, want %q", got, want)
			}
			if got, want := b.runRequest.dnsSearch, []string{"example.test"}; !reflect.DeepEqual(got, want) {
				t.Errorf("DNS search=%q, want %q", got, want)
			}
			if got, want := b.runRequest.dnsOptions, []string{"ndots:2", "rotate"}; !reflect.DeepEqual(got, want) {
				t.Errorf("DNS options=%q, want %q", got, want)
			}
			if got, want := b.runRequest.shmSize, ttcbundle.DefaultShmSizeBytes; got != want {
				t.Errorf("default shared memory size=%d, want %d", got, want)
			}
			if got, want := b.runRequest.ulimits, []ttcbundle.Ulimit{{Name: "stack", Soft: 8388608, Hard: 8388608}}; !reflect.DeepEqual(got, want) {
				t.Errorf("ulimits=%+v, want %+v", got, want)
			}
			wantOutput := ""
			if command == "create" {
				wantOutput = "demo\n"
			}
			if got := stdout.String(); got != wantOutput {
				t.Errorf("output=%q, want %q", got, wantOutput)
			}
			if got := b.created; got != (command == "create") {
				t.Errorf("created=%t for %s", got, command)
			}
		})
	}
}

func TestRunAndCreateRejectInvalidEnvironmentAndLabelFiles(t *testing.T) {
	dir := t.TempDir()
	invalidEnv := filepath.Join(dir, "invalid.env")
	if err := os.WriteFile(invalidEnv, []byte(" =value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	invalidLabels := filepath.Join(dir, "invalid.labels")
	if err := os.WriteFile(invalidLabels, []byte("=value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spacedEnv := filepath.Join(dir, "spaced.env")
	if err := os.WriteFile(spacedEnv, []byte("export NAME=value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"run", "--env-file", filepath.Join(dir, "missing"), "busybox"},
		{"run", "--env-file", invalidEnv, "busybox"},
		{"create", "--env-file", spacedEnv, "busybox"},
		{"create", "--label-file", invalidLabels, "busybox"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 125 {
			t.Errorf("runCommand(%q) status=%d, want 125", args, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("runCommand(%q) reached backend with %+v", args, b.runRequest)
		}
	}
}

func TestRunAndCreateRejectInvalidPullPolicy(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{command, "--pull", "sometimes", "busybox"}, &stdout, &stderr, b); status != 125 {
			t.Errorf("%s invalid pull policy status=%d, want 125", command, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("%s invalid pull policy invoked backend with %+v", command, b.runRequest)
		}
	}
}

func TestRunAndCreateRejectInvalidCapability(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		for _, flagName := range []string{"--cap-add", "--cap-drop"} {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{command, flagName, "not-a-capability", "busybox"}, &stdout, &stderr, b); status != 125 {
				t.Errorf("%s invalid %s status=%d, want 125", command, flagName, status)
			}
			if b.runRequest.reference != "" {
				t.Errorf("%s invalid %s invoked backend", command, flagName)
			}
		}
	}
}

func TestRunAndCreateRejectInvalidShmSize(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		for _, value := range []string{"invalid", "-1"} {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{command, "--shm-size", value, "busybox"}, &stdout, &stderr, b); status != 125 {
				t.Errorf("%s invalid shm size %q status=%d, want 125", command, value, status)
			}
			if b.runRequest.reference != "" {
				t.Errorf("%s invalid shm size invoked backend", command)
			}
		}
	}
}

func TestRunAndCreateRejectInvalidUlimit(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{command, "--ulimit", "nofile=2:1", "busybox"}, &stdout, &stderr, b); status != 125 {
			t.Errorf("%s invalid ulimit status=%d, want 125", command, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("%s invalid ulimit invoked backend", command)
		}
	}
}

func TestRunAndCreateRejectInvalidStopPolicy(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--stop-signal", "SIGINVALID", "busybox"},
		{"create", "--stop-timeout", "-2", "busybox"},
		{"run", "--pids-limit", "-2", "busybox"},
		{"run", "--memory", "-1", "busybox"},
		{"create", "--memory", "1m", "busybox"},
		{"create", "--cpus", "0.001", "busybox"},
		{"run", "--cpu-shares", "1", "busybox"},
		{"run", "--cpus", "1", "--cpu-quota", "50000", "busybox"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 125 {
			t.Errorf("runCommand(%q) status=%d, want 125", args, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("runCommand(%q) invoked backend with %+v", args, b.runRequest)
		}
	}
}

func TestRunAndCreateRejectInvalidNetworkConfiguration(t *testing.T) {
	invalid := [][]string{
		{"--add-host", "missing-address"},
		{"--add-host", "host:host-gateway"},
		{"--dns", "not-an-ip"},
		{"--dns-search", "bad..domain"},
		{"--dns-option", "ndots:2 rotate"},
	}
	for _, command := range []string{"run", "create"} {
		for _, option := range invalid {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			args := append([]string{command}, option...)
			args = append(args, "busybox")
			if status := runCommand(args, &stdout, &stderr, b); status != 125 {
				t.Errorf("runCommand(%q) status=%d, want 125", args, status)
			}
			if b.runRequest.reference != "" {
				t.Errorf("runCommand(%q) invoked backend with %+v", args, b.runRequest)
			}
		}
	}
}

func TestRunAndCreateRejectUnsupportedNetwork(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--network", "bridge", "busybox"},
		{"create", "--net", "sandbox", "busybox"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 125 {
			t.Errorf("runCommand(%q) status=%d, want 125", args, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("runCommand(%q) invoked backend with %+v", args, b.runRequest)
		}
	}
}

func TestRunAndCreateRequireExplicitHostNetworkForkWaiver(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{command, "--network=host", "busybox"}, &stdout, &stderr, b); status != 125 {
			t.Errorf("%s host network without waiver status=%d, want 125", command, status)
		}
		if !strings.Contains(stderr.String(), "--waive-live-fork") {
			t.Errorf("%s host network error=%q, want waiver guidance", command, stderr.String())
		}
		stderr.Reset()
		if status := runCommand([]string{command, "--network=host", "--waive-live-fork", "busybox"}, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%s host network with waiver status=%d: %s", command, status, stderr.String())
		}
		if b.runRequest.liveForkEligible || b.runRequest.liveForkWaiver == "" {
			t.Errorf("%s request eligibility=(%t, %q), want explicit waiver", command, b.runRequest.liveForkEligible, b.runRequest.liveForkWaiver)
		}
	}
}

// TestRunFailsWithDockerStatuses checks that ttc run fails as Docker's run
// does: with 127 or 126 when the runtime did not start the container's
// process for want of its executable or for lack of permission, with 125 for
// its other failures, and with the container's own status; ttc create, as
// Docker's, with 125 for options that are not valid and otherwise with 1; and
// ttc start with 1.
func TestRunFailsWithDockerStatuses(t *testing.T) {
	startFailure := func(diagnostic string) error {
		return errors.Join(fmt.Errorf("starting container: %w", &runtimeStartError{status: 128, diagnostic: diagnostic}), errors.New("cleanup"))
	}
	for _, test := range []struct {
		name      string
		args      []string
		err       error
		runStatus int
		want      int
	}{
		{name: "executable not found", args: []string{"run", "busybox", "nope"}, err: startFailure(`starting sandbox: error finding executable "nope" in PATH [/bin]: no such file or directory`), want: 127},
		{name: "executable not permitted", args: []string{"container", "run", "busybox", "/etc/passwd"}, err: startFailure("creating process: failed to load /etc/passwd: permission denied"), want: 126},
		{name: "executable a directory", args: []string{"run", "busybox", "/etc"}, err: startFailure("exec: /etc: is a directory"), want: 126},
		{name: "working directory a file", args: []string{"run", "-w", "/etc/passwd", "busybox", "pwd"}, err: startFailure(`failed to create process working directory "/etc/passwd": not a directory`), want: 125},
		{name: "other failure", args: []string{"run", "busybox"}, err: errors.New(`image "busybox" is not present locally`), want: 125},
		{name: "flag", args: []string{"run", "--zzgnosuchflag", "busybox"}, want: 125},
		{name: "container status", args: []string{"run", "busybox", "false"}, runStatus: 3, want: 3},
		{name: "start", args: []string{"start", "web"}, err: startFailure("no such file or directory"), want: 1},
		{name: "create failure", args: []string{"create", "busybox"}, err: errors.New(`image "busybox" is not present locally`), want: 1},
		{name: "create option", args: []string{"container", "create", "--pull", "sometimes", "busybox"}, want: 125},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &fakeBackend{err: test.err, runStatus: test.runStatus}
			var stdout, stderr bytes.Buffer
			if status := runCommand(test.args, &stdout, &stderr, b); status != test.want {
				t.Errorf("%q status=%d, want %d (stderr %q)", test.args, status, test.want, stderr.String())
			}
			if test.err != nil && !strings.Contains(stderr.String(), test.err.Error()) {
				t.Errorf("%q stderr=%q, want the failure %q", test.args, stderr.String(), test.err)
			}
		})
	}
}

func TestRunRejectsInvalidLogOptions(t *testing.T) {
	for _, option := range []string{"max-size=0", "max-size=nope", "max-file=0", "labels=one,,two", "env-regex=[", "unknown=value", "missing"} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{"run", "--log-opt", option, "busybox"}, &stdout, &stderr, b); status != 125 {
			t.Errorf("--log-opt %q status=%d, want 125", option, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("--log-opt %q invoked backend with %+v", option, b.runRequest)
		}
	}
}

func TestRunAndCreateValidateLogDrivers(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		for _, args := range [][]string{
			{command, "--log-driver", "journald", "busybox"},
			{command, "--log-driver", "none", "--log-opt", "max-file=2", "busybox"},
		} {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			if status := runCommand(args, &stdout, &stderr, b); status != 125 {
				t.Errorf("runCommand(%q) status=%d, want 125", args, status)
			}
			if b.runRequest.reference != "" {
				t.Errorf("runCommand(%q) invoked backend with %+v", args, b.runRequest)
			}
		}
		b := &fakeBackend{containerID: strings.Repeat("b", 64)}
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{command, "--log-driver", "none", "busybox"}, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%s --log-driver none status=%d, stderr=%q", command, status, stderr.String())
		}
		if b.runRequest.logDriver != "none" {
			t.Errorf("%s log driver=%q, want none", command, b.runRequest.logDriver)
		}
	}
}

// TestRunAndCreateRefuseAHostnameLinuxCannotHold checks that run and create
// refuse a hostname longer than 64 bytes, as Docker's do, and take one of 64.
// Docker's daemon refuses it, so its run fails with 125 and its create with 1.
func TestRunAndCreateRefuseAHostnameLinuxCannotHold(t *testing.T) {
	for _, command := range []struct {
		name   string
		status int
	}{{"run", 125}, {"create", 1}} {
		for _, flag := range []string{"--hostname", "-h"} {
			long := strings.Repeat("a", 65)
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{command.name, flag, long, "busybox"}, &stdout, &stderr, b); status != command.status {
				t.Errorf("%s %s of 65 bytes: status=%d, want %d", command.name, flag, status, command.status)
			}
			if want := "hostname \"" + long + "\" is too long (maximum 64 bytes)"; !strings.Contains(stderr.String(), want) {
				t.Errorf("%s %s of 65 bytes: stderr=%q, want %q", command.name, flag, stderr.String(), want)
			}
			if b.runRequest.reference != "" {
				t.Errorf("%s %s of 65 bytes invoked the backend with %+v", command.name, flag, b.runRequest)
			}
			b = &fakeBackend{containerID: strings.Repeat("b", 64)}
			stdout.Reset()
			stderr.Reset()
			if status := runCommand([]string{command.name, flag, long[:64], "busybox"}, &stdout, &stderr, b); status != 0 {
				t.Errorf("%s %s of 64 bytes: status=%d, stderr=%q", command.name, flag, status, stderr.String())
			}
			if b.runRequest.hostname != long[:64] {
				t.Errorf("%s %s of 64 bytes: hostname=%q", command.name, flag, b.runRequest.hostname)
			}
		}
	}
}

func TestParseImmutableHostMountAssertion(t *testing.T) {
	mounts, err := parseHostMounts([]string{"/host/a:/data:ro,immutable-source"}, []string{"type=bind,source=/host/b,target=/config,readonly,immutable-source=true"})
	if err != nil {
		t.Fatalf("parseHostMounts: %v", err)
	}
	if len(mounts) != 2 || !mounts[0].ImmutableSource || !mounts[1].ImmutableSource {
		t.Errorf("immutable host mounts=%+v", mounts)
	}
}

// A host bind with no mode, or rw, binds the host path itself, writable, as
// Docker does; ro, copy and lazy_copy are explicit.
func TestWritableHostMountsDefaultToDirect(t *testing.T) {
	for _, input := range []struct {
		volumes []string
		mounts  []string
	}{
		{volumes: []string{"/host:/data"}},
		{volumes: []string{"/host:/data:rw"}},
		{mounts: []string{"type=bind,source=/host,target=/data"}},
	} {
		mounts, err := parseHostMounts(input.volumes, input.mounts)
		if err != nil {
			t.Fatal(err)
		}
		if len(mounts) != 1 || !mounts[0].Direct || mounts[0].ManagedCoW || mounts[0].Readonly || mounts[0].Copy {
			t.Errorf("writable host mounts of %+v=%+v", input, mounts)
		}
	}
	for _, value := range []string{"/host:/data:ro,rw", "/host:/data:immutable-source", "/host:/data:rw,immutable-source"} {
		if mounts, err := parseHostMounts([]string{value}, nil); err == nil {
			t.Errorf("parseHostMounts(%q)=%+v, want an error", value, mounts)
		}
	}
}

// Only a family that waives live forks binds a host path writable.
func TestRunAndCreateRequireForkWaiverForWritableHostBind(t *testing.T) {
	for _, command := range []string{"run", "create"} {
		for _, bind := range [][]string{{"-v", "/host:/data"}, {"-v", "/host:/data:rw"}, {"--mount", "type=bind,source=/host,target=/data"}} {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			args := append(append([]string{command}, bind...), "busybox")
			if status := runCommand(args, &stdout, &stderr, b); status != 125 {
				t.Errorf("%q without waiver status=%d, want 125", args, status)
			}
			if !strings.Contains(stderr.String(), "--waive-live-fork") || !strings.Contains(stderr.String(), ":lazy_copy") {
				t.Errorf("%q error=%q, want waiver and lazy_copy guidance", args, stderr.String())
			}
			stderr.Reset()
			args = append(append([]string{command, "--waive-live-fork"}, bind...), "busybox")
			if status := runCommand(args, &stdout, &stderr, b); status != 0 {
				t.Fatalf("%q status=%d: %s", args, status, stderr.String())
			}
			if mounts := b.runRequest.hostMounts; len(mounts) != 1 || !mounts[0].Direct {
				t.Errorf("%q host mounts=%+v, want one direct bind", args, mounts)
			}
			if b.runRequest.liveForkEligible || b.runRequest.liveForkWaiver != "explicit waiver for a writable host bind" {
				t.Errorf("%q eligibility=(%t, %q), want the writable bind's waiver", args, b.runRequest.liveForkEligible, b.runRequest.liveForkWaiver)
			}
		}
		// The explicit modes keep live forks.
		for _, mode := range []string{"ro", "copy", "lazy_copy"} {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{command, "-v", "/host:/data:" + mode, "busybox"}, &stdout, &stderr, b); status != 0 {
				t.Fatalf("%s :%s status=%d: %s", command, mode, status, stderr.String())
			}
			if !b.runRequest.liveForkEligible {
				t.Errorf("%s :%s waived live forks", command, mode)
			}
		}
	}
}

func TestRunAndCreateRejectImagePlatformOverride(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--platform", "linux/arm64", "busybox"},
		{"create", "--platform=linux/arm64", "busybox"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 125 {
			t.Errorf("runCommand(%q) status=%d, want 125", args, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("runCommand(%q) invoked backend with %+v", args, b.runRequest)
		}
		if !strings.Contains(stderr.String(), "flag provided but not defined: -platform") {
			t.Errorf("runCommand(%q) stderr=%q, want unsupported platform flag", args, stderr.String())
		}
	}
}

func TestRunRejectsInvalidFilesystemMounts(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--tmpfs", "relative", "busybox"},
		{"run", "--tmpfs", "/scratch:mode=0899", "busybox"},
		{"run", "--tmpfs", "/scratch:size=zero", "busybox"},
		{"run", "--tmpfs", "/scratch:unknown", "busybox"},
		{"run", "--mount", "type=tmpfs,target=/scratch,source=host", "busybox"},
		{"run", "--mount", "type=proc,target=relative", "busybox"},
		{"run", "--mount", "type=proc,target=/alt-proc,size=1m", "busybox"},
		{"run", "--mount", "type=tmpfs,target=/scratch,tmpfs-size=2m", "busybox"},
		{"run", "--tmpfs", "/scratch:uid=-1", "busybox"},
		{"run", "--tmpfs", "/scratch:nr_blocks=10%", "busybox"},
		{"run", "--mount", "type=sysfs,target=/alt-sys,readonly=maybe", "busybox"},
		{"run", "--mount", "type=tmpfs,target=/scratch,target=/again", "busybox"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 125 {
			t.Errorf("runCommand(%q) status=%d, want 125", args, status)
		}
		if b.runRequest.reference != "" {
			t.Errorf("runCommand(%q) invoked backend with %+v", args, b.runRequest)
		}
	}
}

func TestRunForwardsContainerExitStatus(t *testing.T) {
	b := &fakeBackend{runStatus: 42}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"run", "busybox", "false"}, &stdout, &stderr, b); status != 42 {
		t.Fatalf("run status=%d, want 42; stderr=%q", status, stderr.String())
	}
}

func TestCreateAndStart(t *testing.T) {
	containerID := strings.Repeat("b", 64)
	b := &fakeBackend{containerID: containerID}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"create", "--name", "demo", "-it", "--rm", "--stop-signal", "SIGQUIT", "--stop-timeout", "4", "-h", "create-host", "--net", "host", "--waive-live-fork", "busybox", "sleep", "30"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("create status=%d, stderr=%q", status, stderr.String())
	}
	if !b.created || b.runRequest.name != "demo" || b.runRequest.pullPolicy != "missing" || b.runRequest.hostname != "create-host" || b.runRequest.networkMode != "host" || b.runRequest.liveForkEligible || b.runRequest.liveForkWaiver == "" || !b.runRequest.interactive || !b.runRequest.terminal || !b.runRequest.autoRemove || b.runRequest.stopSignal != "SIGQUIT" || b.runRequest.stopTimeout != 4 || strings.Join(b.runRequest.args, " ") != "sleep 30" {
		t.Errorf("create request=%+v created=%t", b.runRequest, b.created)
	}
	if got, want := stdout.String(), containerID+"\n"; got != want {
		t.Errorf("create output=%q, want %q", got, want)
	}
	stdout.Reset()
	if status := runCommand([]string{"start", "demo@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("start status=%d, stderr=%q", status, stderr.String())
	}
	if b.started != (selector{container: "demo", branch: "main"}) || !b.startDetach || b.startInteractive {
		t.Errorf("start target=%v detach=%t interactive=%t", b.started, b.startDetach, b.startInteractive)
	}
	if stdout.String() != "demo@main\n" {
		t.Errorf("start output=%q", stdout.String())
	}
	stdout.Reset()
	if status := runCommand([]string{"start", containerID}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("start by container ID status=%d, stderr=%q", status, stderr.String())
	}
	if b.started != (selector{container: containerID, branch: defaultBranchID}) {
		t.Errorf("start by container ID target=%v", b.started)
	}
	if got, want := stdout.String(), containerID+"\n"; got != want {
		t.Errorf("start by container ID output=%q, want %q", got, want)
	}
}

func TestStartMultipleAndContainerAliases(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"container", "start", "one@main", "two@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("container start status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "one@main\ntwo@child\n"; got != want {
		t.Errorf("multi-start output=%q, want %q", got, want)
	}
	if got, want := b.startCalls, []startCall{{target: selector{container: "one", branch: "main"}, detach: true}, {target: selector{container: "two", branch: "child"}, detach: true}}; !reflect.DeepEqual(got, want) {
		t.Errorf("start calls=%+v, want %+v", got, want)
	}

	b = &fakeBackend{}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"start", "--attach", "one@main", "two@main"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("multi-start accepted --attach")
	}
	if len(b.startCalls) != 0 {
		t.Errorf("rejected attached multi-start made calls %+v", b.startCalls)
	}

	b = &fakeBackend{inspectInfo: InspectInfo{ID: "demo", Name: "/demo"}}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"container", "inspect", "-f", "{{.Id}}|{{.ID}}|{{json .}}", "demo"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("container inspect status=%d, stderr=%q", status, stderr.String())
	}
	if got := stdout.String(); !strings.HasPrefix(got, "demo|demo|") || !strings.Contains(got, `"Id":"demo"`) || strings.Contains(got, `"ID":`) {
		t.Errorf("Docker and legacy ID template output=%q", got)
	}

	if status := runCommand([]string{"container", "unknown"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("container namespace accepted an unknown command")
	}
}

func TestAttach(t *testing.T) {
	b := &fakeBackend{waitStatus: uint32(7 << 8)}
	var stdout, stderr bytes.Buffer
	status := runCommand([]string{"attach", "-i", "--exec", "exec-one", "--detach-keys", "ctrl-a,z", "demo@child"}, &stdout, &stderr, b)
	if status != 7 {
		t.Fatalf("attach status=%d, stderr=%q", status, stderr.String())
	}
	if b.attached.target != (selector{container: "demo", branch: "child"}) || b.attached.execID != "exec-one" || !b.attached.stdin || !b.attached.stdout || !b.attached.stderr {
		t.Errorf("attach request=%+v", b.attached)
	}
	if got, want := b.attached.detachKeys, []byte{1, 'z'}; !bytes.Equal(got, want) {
		t.Errorf("attach detach keys=%v, want %v", got, want)
	}
}

// As Docker's attach, an attachment forwards no input to the init of a
// container made without -i, which has read end of file, and forwards it to
// one made with -i, to a terminal and to an exec session.
func TestForwardsAttachedInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		info   ttcbundle.ContainerInfo
		execID string
		want   bool
	}{
		{name: "init without -i"},
		{name: "init with -i", info: ttcbundle.ContainerInfo{OpenStdin: true}, want: true},
		{name: "init with -t", info: ttcbundle.ContainerInfo{Terminal: true}, want: true},
		{name: "exec session", execID: "exec-one", want: true},
	} {
		if got := forwardsAttachedInput(tc.info, tc.execID, true); got != tc.want {
			t.Errorf("%s: forwards input %t, want %t", tc.name, got, tc.want)
		}
		if forwardsAttachedInput(tc.info, tc.execID, false) {
			t.Errorf("%s: forwards input that was not asked for", tc.name)
		}
	}
}

func TestAttachStreamSelection(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		stdin  bool
		stdout bool
		stderr bool
	}{
		{name: "output", args: []string{"--no-stdin"}, stdout: true, stderr: true},
		{name: "stdin-only", args: []string{"-i", "--no-stdout", "--no-stderr"}, stdin: true},
		{name: "stdout-only", args: []string{"--no-stderr"}, stdout: true},
		{name: "stderr-only", args: []string{"--no-stdout"}, stderr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			args := append([]string{"attach"}, test.args...)
			args = append(args, "demo@main")
			if status := runCommand(args, &stdout, &stderr, b); status != 0 {
				t.Fatalf("attach status=%d, stderr=%q", status, stderr.String())
			}
			if b.attached.stdin != test.stdin || b.attached.stdout != test.stdout || b.attached.stderr != test.stderr {
				t.Errorf("attach streams=(stdin=%t stdout=%t stderr=%t), want (%t %t %t)",
					b.attached.stdin, b.attached.stdout, b.attached.stderr, test.stdin, test.stdout, test.stderr)
			}
		})
	}
	for _, args := range [][]string{
		{"attach", "--no-stdout", "--no-stderr", "demo@main"},
		{"attach", "-i", "--no-stdin", "demo@main"},
		{"attach", "-i", "--takeover", "demo@main"},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status != 1 {
			t.Errorf("runCommand(%q) status=%d, want 1", args, status)
		}
		if b.attached.target.container != "" {
			t.Errorf("rejected attach reached backend with %+v", b.attached)
		}
	}
}

func TestAttachDetachIsSuccess(t *testing.T) {
	b := &fakeBackend{err: errDetached}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"attach", "-i", "demo@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("attach status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := b.attached.detachKeys, defaultDetachKeys; !bytes.Equal(got, want) {
		t.Errorf("default detach keys=%v, want %v", got, want)
	}
}

// TestAttachFollowsAnInitFromNow checks that an attachment to a branch's init
// prints what it writes from now on, as Docker's does, and one to an exec
// session what its console log retains as well, which shows a harness that
// reattaches to the session the prompt its program waits at.
func TestAttachFollowsAnInitFromNow(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		fromNow bool
	}{
		{args: []string{"attach", "demo@main"}, fromNow: true},
		{args: []string{"attach", "-i", "--no-stderr", "demo@main"}, fromNow: true},
		{args: []string{"attach", "--exec", "exec-one", "demo@main"}},
		{args: []string{"attach", "-i", "--exec", "exec-one", "demo@main"}},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(tc.args, &stdout, &stderr, b); status != 0 {
			t.Fatalf("runCommand(%q) status=%d, stderr=%q", tc.args, status, stderr.String())
		}
		if b.attached.fromNow != tc.fromNow {
			t.Errorf("runCommand(%q) attaches from now on: %t, want %t", tc.args, b.attached.fromNow, tc.fromNow)
		}
	}
}

// TestOpenAttachedConsoleLog checks where an attachment starts to read its
// console log: one from now on to a process that has not exited past what the
// process wrote before it, and any other at the oldest output the log
// retains, with the exit status of a process that has exited.
func TestOpenAttachedConsoleLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fromNow bool
		exited  bool
		want    string
	}{
		{name: "from now on, running", fromNow: true, want: "after\n"},
		{name: "from now on, exited", fromNow: true, exited: true, want: "before\nproblem\n"},
		{name: "from the oldest output, running", want: "before\nproblem\nafter\n"},
		{name: "from the oldest output, exited", exited: true, want: "before\nproblem\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			paths := ttcbundle.ConsolePaths{Log: filepath.Join(dir, "init.log"), WaitStatus: filepath.Join(dir, "init.status")}
			log, err := os.OpenFile(paths.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			if err := ttcconsole.WriteFrame(log, ttcconsole.StreamStdout, []byte("before\n")); err != nil {
				t.Fatal(err)
			}
			if err := ttcconsole.WriteFrame(log, ttcconsole.StreamStderr, []byte("problem\n")); err != nil {
				t.Fatal(err)
			}
			if tc.exited {
				if err := ttcconsole.WriteWaitStatus(paths.WaitStatus, 5<<8); err != nil {
					t.Fatal(err)
				}
			}
			follower, waitResult, err := openAttachedConsoleLog(paths, defaultConsoleLogFiles, tc.fromNow)
			if err != nil {
				t.Fatalf("openAttachedConsoleLog: %v", err)
			}
			defer follower.file.Close()
			if got := waitResult != nil; got != tc.exited {
				t.Fatalf("exit status found: %t, want %t", got, tc.exited)
			}
			if waitResult != nil && waitResult.status != 5<<8 {
				t.Errorf("exit status %#x, want %#x", waitResult.status, 5<<8)
			}
			if !tc.exited {
				if err := ttcconsole.WriteFrame(log, ttcconsole.StreamStdout, []byte("after\n")); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			if _, err := follower.drain(&output, &output); err != nil {
				t.Fatalf("drain: %v", err)
			}
			if got := output.String(); got != tc.want {
				t.Errorf("attached output %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseDetachKeys(t *testing.T) {
	for _, test := range []struct {
		value string
		want  []byte
	}{
		{value: "ctrl-p,ctrl-q", want: []byte{0x10, 0x11}},
		{value: "CTRL-@,ctrl-[,ctrl-\\,ctrl-_,x", want: []byte{0, 27, 28, 31, 'x'}},
	} {
		got, err := parseDetachKeys(test.value)
		if err != nil {
			t.Errorf("parseDetachKeys(%q): %v", test.value, err)
		} else if !bytes.Equal(got, test.want) {
			t.Errorf("parseDetachKeys(%q)=%v, want %v", test.value, got, test.want)
		}
	}
	for _, value := range []string{"", "ctrl-", "ctrl-1", "too-long"} {
		if _, err := parseDetachKeys(value); err == nil {
			t.Errorf("parseDetachKeys(%q) succeeded", value)
		}
	}
}

func TestDetachKeyFilterAcrossReads(t *testing.T) {
	filter := detachKeyFilter{sequence: append([]byte(nil), defaultDetachKeys...)}
	output, detached := filter.push([]byte("hello\x10"))
	if got, want := string(output), "hello"; got != want || detached {
		t.Fatalf("first push=(%q, %t), want (%q, false)", got, detached, want)
	}
	output, detached = filter.push([]byte("\x11ignored"))
	if len(output) != 0 || !detached {
		t.Fatalf("second push=(%q, %t), want (empty, true)", output, detached)
	}
	if pending := filter.flush(); len(pending) != 0 {
		t.Errorf("flush after detach=%q, want empty", pending)
	}
}

func TestDetachKeyFilterForwardsNearMatchAndFlushesPrefix(t *testing.T) {
	filter := detachKeyFilter{sequence: append([]byte(nil), defaultDetachKeys...)}
	output, detached := filter.push([]byte{'a', 0x10, 'x', 0x10})
	if got, want := output, []byte{'a', 0x10, 'x'}; !bytes.Equal(got, want) || detached {
		t.Fatalf("push=(%v, %t), want (%v, false)", got, detached, want)
	}
	if got, want := filter.flush(), []byte{0x10}; !bytes.Equal(got, want) {
		t.Errorf("flush=%v, want %v", got, want)
	}
}

func TestLogs(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	since := "2026-07-17T01:02:03.123456789Z"
	until := "2026-07-17T02:03:04Z"
	if status := runCommand([]string{"logs", "--follow", "--exec", "exec-one", "--tail", "7", "--since", since, "--until", until, "--timestamps", "--details", "demo@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("logs status=%d, stderr=%q", status, stderr.String())
	}
	options := b.logsOptions
	if b.logsTarget != (selector{container: "demo", branch: "child"}) || options.ExecID != "exec-one" || !options.Follow || options.Tail != 7 || !options.Timestamps || !options.Details {
		t.Errorf("logs target=%+v options=%+v", b.logsTarget, options)
	}
	if options.Since == nil || options.Since.Format(time.RFC3339Nano) != since || options.Until == nil || options.Until.Format(time.RFC3339Nano) != until {
		t.Errorf("logs time options=%+v", options)
	}
	if status := runCommand([]string{"logs", "--tail", "invalid", "demo@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("logs with Docker-compatible invalid tail status=%d, stderr=%q", status, stderr.String())
	}
	if b.logsOptions.Tail != -1 {
		t.Errorf("invalid --tail selected %d, want all (-1)", b.logsOptions.Tail)
	}
	if status := runCommand([]string{"logs", "--since", "not-a-time", "demo@main"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("logs accepted an invalid --since value")
	}
}

// A family made and not started, being dehydrated or dehydrated has no
// process whose console a follower could follow: its logs are what it wrote,
// and following them ends there.
func TestLogsOfABranchWithoutAProcess(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\necho \"unexpected command: $*\" >&2\nexit 2\n"), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	for name, state := range map[string]string{"made": "created", "going": "dehydrating", "cold": "dehydrated"} {
		containerDir := filepath.Join(dataRoot, "containers", name)
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
			Name: name, BundleDir: bundleDir, State: state, CreatedAt: time.Now(),
			Branches: []ttcbundle.BranchInfo{{ID: "main", State: state}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"going", "cold"} {
		consoleDir := filepath.Join(dataRoot, "containers", name, "console")
		if err := os.MkdirAll(consoleDir, 0700); err != nil {
			t.Fatal(err)
		}
		log, err := os.Create(filepath.Join(consoleDir, "main.log"))
		if err != nil {
			t.Fatal(err)
		}
		if err := ttcconsole.WriteFrame(log, ttcconsole.StreamStdout, []byte(name+"\n")); err != nil {
			t.Fatal(err)
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, stdout: &stdout, stderr: &stderr}
	if err := b.logs(selector{container: "made", branch: "main"}, logsOptions{Tail: -1}); err != nil || stdout.Len() != 0 {
		t.Errorf("logs of a family made and not started: %v, %q; want none", err, stdout.String())
	}
	for _, name := range []string{"going", "cold"} {
		stdout.Reset()
		if err := b.logs(selector{container: name, branch: "main"}, logsOptions{Tail: -1, Follow: true}); err != nil || stdout.String() != name+"\n" {
			t.Errorf("logs of family %s, followed: %v, %q; want %q", name, err, stdout.String(), name+"\n")
		}
	}
}

func TestParseLogTime(t *testing.T) {
	now := time.Date(2026, 7, 17, 3, 0, 0, 0, time.FixedZone("", 8*3600))
	local := now.Location()
	tests := map[string]time.Time{
		"2026-07-17T01:02:03.123456789Z": time.Date(2026, 7, 17, 1, 2, 3, 123456789, time.UTC),
		"60.25":                          time.Unix(60, 250000000).UTC(),
		"-1.5":                           time.Unix(-1, -500000000).UTC(),
		"90m":                            now.Add(-90 * time.Minute),
		// As Docker's: 0 is the epoch; a time may end at its date, hour or
		// minute, and one that names no zone is in now's.
		"0":                             time.Unix(0, 0),
		"2026-07-16":                    time.Date(2026, 7, 16, 0, 0, 0, 0, local),
		"2026-07-16T05":                 time.Date(2026, 7, 16, 5, 0, 0, 0, local),
		"2026-07-16T05:06":              time.Date(2026, 7, 16, 5, 6, 0, 0, local),
		"2026-07-16T05:06:07":           time.Date(2026, 7, 16, 5, 6, 7, 0, local),
		"2026-07-16T05:06:07.5":         time.Date(2026, 7, 16, 5, 6, 7, 500000000, local),
		"2026-07-16T05:06:07Z":          time.Date(2026, 7, 16, 5, 6, 7, 0, time.UTC),
		"2026-07-16T05:06:07+02:00":     time.Date(2026, 7, 16, 3, 6, 7, 0, time.UTC),
		"2026-07-16T05:06:07-02:00":     time.Date(2026, 7, 16, 7, 6, 7, 0, time.UTC),
		"2026-07-16T05:06-02:00":        time.Date(2026, 7, 16, 7, 6, 0, 0, time.UTC),
		"2026-07-16T05Z":                time.Date(2026, 7, 16, 5, 0, 0, 0, time.UTC),
		"2026-07-16T05:06:07.25+01:00":  time.Date(2026, 7, 16, 4, 6, 7, 250000000, time.UTC),
		"2026-07-16T05:06:07.25-01:00":  time.Date(2026, 7, 16, 6, 6, 7, 250000000, time.UTC),
		"1784160000":                    time.Unix(1784160000, 0),
		"2026-07-16T05:06:07.123456789": time.Date(2026, 7, 16, 5, 6, 7, 123456789, local),
	}
	for input, want := range tests {
		got, err := parseLogTime(input, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseLogTime(%q)=%v, %v; want %v", input, got, err, want)
		}
	}
	for input, want := range map[string]string{
		"2026-13-01":  `parsing time "2026-13-01": month out of range`,
		"2026-07-16T": `parsing time "2026-07-16T"`,
		"-10m":        "duration must not be negative",
		"nonsense":    "must be an RFC3339 timestamp, Unix timestamp, or Go duration",
		"12:00":       "must be an RFC3339 timestamp, Unix timestamp, or Go duration",
	} {
		if _, err := parseLogTime(input, now); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parseLogTime(%q) error=%v, want %q", input, err, want)
		}
	}
}

func TestConsoleLogOutputFiltersAndPrefixesLines(t *testing.T) {
	since := time.Date(2026, 7, 17, 1, 0, 0, 0, time.UTC)
	until := since.Add(2 * time.Second)
	output := newConsoleLogOutput(logsOptions{Since: &since, Until: &until, Timestamps: true, Details: true}, map[string]string{"zeta": "two", "alpha": "one"})
	var stdout, stderr bytes.Buffer
	frames := []ttcconsole.Frame{
		{Stream: ttcconsole.StreamStdout, Timestamp: since.Add(-time.Second), Data: []byte("old\n")},
		{Stream: ttcconsole.StreamStdout, Timestamp: since, Data: []byte("one\ntwo")},
		{Stream: ttcconsole.StreamStdout, Timestamp: since.Add(time.Second), Data: []byte("-continued\nthree\n")},
		{Stream: ttcconsole.StreamStderr, Timestamp: until, Data: []byte("problem\n")},
		{Stream: ttcconsole.StreamStderr, Timestamp: until.Add(time.Nanosecond), Data: []byte("new\n")},
	}
	for _, frame := range frames {
		if err := output.write(frame, &stdout, &stderr); err != nil {
			t.Fatalf("write(%+v): %v", frame, err)
		}
	}
	wantStdout := "2026-07-17T01:00:00Z alpha=one,zeta=two one\n2026-07-17T01:00:00Z alpha=one,zeta=two two-continued\n2026-07-17T01:00:01Z alpha=one,zeta=two three\n"
	if got := stdout.String(); got != wantStdout {
		t.Errorf("stdout=%q, want %q", got, wantStdout)
	}
	if got, want := stderr.String(), "2026-07-17T01:00:02Z alpha=one,zeta=two problem\n"; got != want {
		t.Errorf("stderr=%q, want %q", got, want)
	}
}

func TestConsoleLogTailPreservesGlobalLineOrderAndStreams(t *testing.T) {
	tail := &consoleLogTail{limit: 3}
	stdout := tail.writer(ttcconsole.StreamStdout)
	stderr := tail.writer(ttcconsole.StreamStderr)
	stdout.Write([]byte("drop\nkeep-out"))
	stderr.Write([]byte("keep-err-1\nkeep-err-2\n"))
	stdout.Write([]byte("-continued"))

	var gotStdout, gotStderr bytes.Buffer
	if err := tail.flush(&gotStdout, &gotStderr); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got, want := gotStdout.String(), "keep-out-continued"; got != want {
		t.Errorf("stdout=%q, want %q", got, want)
	}
	if got, want := gotStderr.String(), "keep-err-1\nkeep-err-2\n"; got != want {
		t.Errorf("stderr=%q, want %q", got, want)
	}
}

func TestConsoleLogFollowerTailsAcrossRetainedGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.log")
	w, err := ttcconsole.NewRotatingWriter(path, 34)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	for _, value := range []string{"drop\n", "keep-one\n", "keep-two\n"} {
		if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	follower, err := openConsoleLogFollower(path)
	if err != nil {
		t.Fatalf("openConsoleLogFollower: %v", err)
	}
	defer follower.file.Close()
	tail := &consoleLogTail{limit: 2}
	if _, err := follower.drain(tail.writer(ttcconsole.StreamStdout), tail.writer(ttcconsole.StreamStderr)); err != nil {
		t.Fatalf("drain: %v", err)
	}
	var stdout bytes.Buffer
	if err := tail.flush(&stdout, nil); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got, want := stdout.String(), "keep-one\nkeep-two\n"; got != want {
		t.Errorf("stdout=%q, want %q", got, want)
	}
}

func TestConsoleLogFollowerHandlesPartialAppend(t *testing.T) {
	var encoded bytes.Buffer
	for _, frame := range []struct {
		stream byte
		data   string
	}{
		{stream: ttcconsole.StreamStdout, data: "hello"},
		{stream: ttcconsole.StreamStderr, data: "problem"},
		{stream: ttcconsole.StreamStdout},
		{stream: ttcconsole.StreamStderr},
	} {
		if err := ttcconsole.WriteFrame(&encoded, frame.stream, []byte(frame.data)); err != nil {
			t.Fatalf("WriteFrame: %v", err)
		}
	}
	path := filepath.Join(t.TempDir(), "main.log")
	data := encoded.Bytes()
	if err := os.WriteFile(path, data[:5], 0600); err != nil {
		t.Fatalf("writing partial log: %v", err)
	}
	follower, err := openConsoleLogFollower(path)
	if err != nil {
		t.Fatalf("openConsoleLogFollower: %v", err)
	}
	defer follower.file.Close()
	var stdout, stderr bytes.Buffer
	if progress, err := follower.drain(&stdout, &stderr); err != nil || !progress {
		t.Fatalf("draining partial header: progress=%t err=%v", progress, err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("partial frame produced stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	appendFile, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatalf("opening append log: %v", err)
	}
	if _, err := appendFile.Write(data[5:]); err != nil {
		appendFile.Close()
		t.Fatalf("appending log: %v", err)
	}
	if err := appendFile.Close(); err != nil {
		t.Fatalf("closing append log: %v", err)
	}
	if progress, err := follower.drain(&stdout, &stderr); err != nil || !progress {
		t.Fatalf("draining completed frames: progress=%t err=%v", progress, err)
	}
	if got := stdout.String(); got != "hello" {
		t.Errorf("stdout=%q, want hello", got)
	}
	if got := stderr.String(); got != "problem" {
		t.Errorf("stderr=%q, want problem", got)
	}
	if !follower.stdoutEOF || !follower.stderrEOF || len(follower.pending) != 0 {
		t.Errorf("follower state: stdoutEOF=%t stderrEOF=%t pending=%d", follower.stdoutEOF, follower.stderrEOF, len(follower.pending))
	}
}

func TestConsoleLogFollowerFollowsLiveRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.log")
	w, err := ttcconsole.NewRotatingWriter(path, 28)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	for _, value := range []string{"first", "second"} {
		if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	follower, err := openConsoleLogFollower(path)
	if err != nil {
		t.Fatalf("openConsoleLogFollower: %v", err)
	}
	defer follower.file.Close()
	if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStdout, []byte("third")); err != nil {
		t.Fatalf("WriteFrame(third): %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if progress, err := follower.drain(&stdout, &stderr); err != nil || !progress {
		t.Fatalf("drain: progress=%t err=%v", progress, err)
	}
	if got, want := stdout.String(), "firstsecondthird"; got != want {
		t.Errorf("stdout=%q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr=%q, want empty", stderr.String())
	}
}

func TestConsoleLogFollowerReportsRetentionOverrun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.log")
	w, err := ttcconsole.NewRotatingWriterWithFiles(path, 10, 2)
	if err != nil {
		t.Fatalf("NewRotatingWriterWithFiles: %v", err)
	}
	if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStdout, []byte("first")); err != nil {
		t.Fatalf("WriteFrame(first): %v", err)
	}
	follower, err := openConsoleLogFollower(path, 2)
	if err != nil {
		t.Fatalf("openConsoleLogFollower: %v", err)
	}
	defer follower.file.Close()
	for _, value := range []string{"second", "third"} {
		if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var stdout bytes.Buffer
	_, err = follower.drain(&stdout, nil)
	if err == nil || !strings.Contains(err.Error(), "fell behind retention") {
		t.Fatalf("drain error=%v, want retention overrun", err)
	}
	if got, want := stdout.String(), "first"; got != want {
		t.Errorf("stdout before overrun=%q, want %q", got, want)
	}
}
func TestConsoleLogFollowerReplaysRetainedGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.log")
	w, err := ttcconsole.NewRotatingWriter(path, 28)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	for _, value := range []string{"first", "second", "third"} {
		if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStderr, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	follower, err := openConsoleLogFollower(path)
	if err != nil {
		t.Fatalf("openConsoleLogFollower: %v", err)
	}
	defer follower.file.Close()
	var stdout, stderr bytes.Buffer
	if progress, err := follower.drain(&stdout, &stderr); err != nil || !progress {
		t.Fatalf("drain: progress=%t err=%v", progress, err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout=%q, want empty", stdout.String())
	}
	if got, want := stderr.String(), "firstsecondthird"; got != want {
		t.Errorf("stderr=%q, want %q", got, want)
	}
}

func TestConsoleLogFollowerReplaysMultipleGenerations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.log")
	w, err := ttcconsole.NewRotatingWriterWithFiles(path, 10, 3)
	if err != nil {
		t.Fatalf("NewRotatingWriterWithFiles: %v", err)
	}
	for _, value := range []string{"drop", "two", "three", "four"} {
		if err := ttcconsole.WriteFrame(w, ttcconsole.StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	follower, err := openConsoleLogFollower(path, 3)
	if err != nil {
		t.Fatalf("openConsoleLogFollower: %v", err)
	}
	defer follower.file.Close()
	var stdout bytes.Buffer
	if progress, err := follower.drain(&stdout, nil); err != nil || !progress {
		t.Fatalf("drain: progress=%t err=%v", progress, err)
	}
	if got, want := stdout.String(), "twothreefour"; got != want {
		t.Errorf("stdout=%q, want %q", got, want)
	}
}
func TestConsoleDrainHealth(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "console.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("opening lock: %v", err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("locking: %v", err)
	}
	if active, err := consoleDrainActive(lockPath); err != nil || !active {
		t.Fatalf("active probe=(%t, %v), want (true, nil)", active, err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlocking: %v", err)
	}
	if active, err := consoleDrainActive(lockPath); err != nil || active {
		t.Fatalf("inactive probe=(%t, %v), want (false, nil)", active, err)
	}
	errorPath := filepath.Join(dir, "console.error.log")
	if err := os.WriteFile(errorPath, []byte("low-level failure\n"), 0600); err != nil {
		t.Fatalf("writing diagnostic: %v", err)
	}
	if err := consoleDrainStoppedError(errorPath); err == nil || !strings.Contains(err.Error(), "low-level failure") {
		t.Fatalf("consoleDrainStoppedError=%v", err)
	}
}

func TestExecParsesBranchAndDockerStyleOptions(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	args := []string{"exec", "-it", "-e", "A=1", "--workdir", "/work", "--user", "123:456", "--additional-gids", "12", "--additional-gids", "34", "--cap", "CAP_CHOWN", "--cap", "CAP_SYS_PTRACE", "demo@child", "sh", "-c", "echo ok"}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("exec status=%d, stderr=%q", status, stderr.String())
	}
	request := b.execRequest
	if request.target != (selector{container: "demo", branch: "child"}) || !request.interactive || !request.terminal || request.cwd != "/work" || request.user != "123:456" {
		t.Errorf("exec request=%+v", request)
	}
	if got := strings.Join(request.env, " "); got != "A=1" {
		t.Errorf("exec env=%q", got)
	}
	if got, want := request.additionalGIDs, []string{"12", "34"}; !reflect.DeepEqual(got, want) {
		t.Errorf("exec additional GIDs=%v, want %v", got, want)
	}
	if got, want := request.capabilities, []string{"CAP_CHOWN", "CAP_SYS_PTRACE"}; !reflect.DeepEqual(got, want) {
		t.Errorf("exec capabilities=%v, want %v", got, want)
	}
	if got := strings.Join(request.args, " "); got != "sh -c echo ok" {
		t.Errorf("exec args=%q", got)
	}
	if !strings.HasPrefix(request.execID, "exec-") {
		t.Errorf("attached exec has no stable session ID: %q", request.execID)
	}
	if request.retain {
		t.Error("ordinary foreground exec unexpectedly retained its session")
	}
}

func TestExecSessionBeforeCombinedShortOptions(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "--session", "build1", "-dit", "demo@main", "sh"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("exec status=%d, stderr=%q", status, stderr.String())
	}
	if b.execRequest.execID != "build1" || !b.execRequest.detach || !b.execRequest.interactive || !b.execRequest.terminal || !b.execRequest.retain {
		t.Fatalf("exec request=%+v", b.execRequest)
	}
}

func TestExecFailsWithDockerStatuses(t *testing.T) {
	for _, test := range []struct {
		args []string
		want int
	}{
		// Docker's CLI fails an exec whose options it cannot parse with
		// 125, and one that names no container or command with 1.
		{[]string{"exec", "--bogus", "demo@main", "true"}, 125},
		{[]string{"exec", "-e", "=x", "demo@main", "true"}, 125},
		{[]string{"exec", "--env==x"}, 125},
		{[]string{"exec", "demo@main"}, 1},
		{[]string{"exec", "--help"}, 0},
		{[]string{"exec", "-e", " A=1", "-e", "B", "demo@main", "true"}, 0},
	} {
		b := &fakeBackend{}
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != test.want {
			t.Errorf("%q: status=%d, want %d; stderr=%q", test.args, status, test.want, stderr.String())
		}
		if test.want != 0 && b.execRequest.target.container != "" {
			t.Errorf("%q: reached the backend with %+v", test.args, b.execRequest)
		}
	}
}

// The options that ttc, ttcd's daemon and ttcd find a run's, a create's or an
// exec's operands past are those that ttcd's flag sets of the commands take a
// value for, as their help shows them, with run's --node, which ttcd's daemon
// takes. ttc's own list missed --gfx-fork, whose value it took for the image.
func TestValueOptionsAreTtcdsOptions(t *testing.T) {
	for _, test := range []struct {
		commands []string
		options  []string
		extra    []string
	}{
		{[]string{"run", "create"}, protocol.RunValueOptions, []string{"--node"}},
		{[]string{"exec"}, protocol.ExecValueOptions, nil},
	} {
		listed := make(map[string]bool)
		for _, option := range test.options {
			if listed[option] {
				t.Errorf("%s: %s is listed twice", test.commands, option)
			}
			listed[option] = true
		}
		for _, command := range test.commands {
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{command, "--help"}, &stdout, &stderr, &fakeBackend{}); status != 0 {
				t.Fatalf("%s --help: status=%d, stderr=%q", command, status, stderr.String())
			}
			takes := make(map[string]bool)
			for _, option := range test.extra {
				takes[option] = true
			}
			// flag.PrintDefaults names the value of an option that takes
			// one: "  -name string".
			for _, line := range strings.Split(stderr.String(), "\n") {
				fields := strings.Fields(strings.SplitN(line, "\t", 2)[0])
				if !strings.HasPrefix(line, "  -") || len(fields) < 2 {
					continue
				}
				if name := strings.TrimPrefix(fields[0], "-"); len(name) == 1 {
					takes["-"+name] = true
				} else {
					takes["--"+name] = true
				}
			}
			if len(takes) < 10 {
				t.Fatalf("%s --help shows %d options that take a value: %q", command, len(takes), stderr.String())
			}
			for option := range takes {
				if !listed[option] {
					t.Errorf("%s takes a value for %s, which is not listed", command, option)
				}
			}
			for option := range listed {
				if !takes[option] {
					t.Errorf("%s is listed, which %s takes no value for", option, command)
				}
			}
		}
	}
}

func TestExecEnvironmentFile(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	if err := os.WriteFile(envFile, []byte("# comment\nA=1\n\nB=from the file\nTTC_TEST_EXEC_UNSET\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TTC_TEST_EXEC_UNSET", "the daemon's")
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "-e", "B=option", "-e", "TTC_TEST_EXEC_UNSET", "--env-file", envFile, "-it", "demo@main", "env"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("exec status=%d, stderr=%q", status, stderr.String())
	}
	// The file's variables come first, as the options' take precedence.
	// ttcd fills no variable from its own environment: a file's variable
	// named without a value is left out, and an option's unsets the
	// container's.
	if got, want := b.execRequest.env, []string{"A=1", "B=from the file", "B=option", "TTC_TEST_EXEC_UNSET"}; !reflect.DeepEqual(got, want) {
		t.Errorf("exec env=%q, want %q", got, want)
	}
	if b.execRequest.target != (selector{container: "demo", branch: "main"}) || !b.execRequest.interactive || !b.execRequest.terminal || !reflect.DeepEqual(b.execRequest.args, []string{"env"}) {
		t.Errorf("exec request=%+v", b.execRequest)
	}
	for _, test := range []struct {
		args    []string
		backend backend
		want    string
	}{
		{[]string{"exec", "--env-file", filepath.Join(dir, "missing"), "demo@main", "true"}, &fakeBackend{}, "opening environment file"},
		{[]string{"exec", "--env-file", envFile, "--process", filepath.Join(dir, "process.json"), "demo@main"}, &fakeBackend{}, "--process cannot be combined with --env, --env-file"},
		// ttcd opens no file for a member of the group it is shared with:
		// the member's ttc reads it.
		{[]string{"exec", "--env-file", envFile, "demo@main", "true"}, &runtimeBackend{requester: &daemonRequester{UID: os.Geteuid() + 1}}, "reads no environment or label file for a member"},
	} {
		stderr.Reset()
		if status := runCommand(test.args, &stdout, &stderr, test.backend); status == 0 || !strings.Contains(stderr.String(), test.want) {
			t.Errorf("%q: status=%d, stderr=%q, want %q", test.args, status, stderr.String(), test.want)
		}
	}
}

func TestExecProcessFileControlsCompleteProcess(t *testing.T) {
	dir := t.TempDir()
	processPath := filepath.Join(dir, "process.json")
	data, err := json.Marshal(specs.Process{
		Terminal: true,
		Args:     []string{"sh", "-c", "echo process"},
		Cwd:      "/work",
		User:     specs.User{UID: 123, GID: 456, AdditionalGids: []uint32{12, 34}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(processPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "-di", "--process", processPath, "demo@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("exec --process status=%d, stderr=%q", status, stderr.String())
	}
	request := b.execRequest
	if request.processPath != processPath || !request.detach || !request.interactive || !request.terminal || len(request.args) != 0 {
		t.Fatalf("exec --process request=%+v", request)
	}
	b = &fakeBackend{}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"exec", "--process", processPath, "--env", "A=1", "demo"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("exec --process accepted a CLI process override")
	}
	if b.execRequest.processPath != "" {
		t.Fatalf("rejected --process invocation reached backend: %+v", b.execRequest)
	}
}

func TestExecDetachReturnsQualifiedSessionID(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "-dit", "demo@child", "sleep", "30"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("detached exec status=%d, stderr=%q", status, stderr.String())
	}
	request := b.execRequest
	if !request.detach || !request.interactive || !request.terminal || !request.retain || !strings.HasPrefix(request.execID, "exec-") {
		t.Fatalf("detached exec request=%+v", request)
	}
	want := "demo@child:" + request.execID + "\n"
	if got := stdout.String(); got != want {
		t.Fatalf("detached exec output=%q, want %q", got, want)
	}
}

func TestExecNamedDurableSession(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "--session", "build1", "-d", "demo@child", "make"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("named detached exec status=%d, stderr=%q", status, stderr.String())
	}
	if got := b.execRequest.execID; got != "build1" {
		t.Fatalf("exec session=%q, want build1", got)
	}
	if !b.execRequest.retain {
		t.Fatal("named exec did not retain its session")
	}
	if got, want := stdout.String(), "demo@child:build1\n"; got != want {
		t.Fatalf("detached exec output=%q, want %q", got, want)
	}

	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"exec", "--session", "../escape", "-d", "demo@child", "true"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("exec accepted an unsafe session name")
	}
}

func TestExecSessionControls(t *testing.T) {
	created := time.Date(2026, time.July, 17, 2, 3, 4, 0, time.UTC)
	b := &fakeBackend{execSessionList: []runscExecSession{{
		ID: "exec-abc", PID: 7, State: "running", Terminal: true, CreatedAt: created,
	}}, waitStatus: uint32(7 << 8)}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "ls", "demo@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("exec ls status=%d, stderr=%q", status, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "exec-abc") || !strings.Contains(got, "running") {
		t.Fatalf("exec ls output=%q", got)
	}
	stdout.Reset()
	if status := runCommand([]string{"exec", "wait", "demo@child:exec-abc"}, &stdout, &stderr, b); status != 0 || stdout.String() != "7\n" {
		t.Fatalf("exec wait status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if status := runCommand([]string{"exec", "kill", "--signal", "TERM", "demo@child:exec-abc"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("exec kill status=%d, stderr=%q", status, stderr.String())
	}
	if b.execControlTarget != (selector{container: "demo", branch: "child"}) || b.execControlID != "exec-abc" || b.execControlSignal != 15 {
		t.Fatalf("exec control target=%+v id=%q signal=%d", b.execControlTarget, b.execControlID, b.execControlSignal)
	}
	if stdout.String() != "demo@child:exec-abc\n" {
		t.Fatalf("exec kill output=%q", stdout.String())
	}
}

func TestDiffHumanAndJSON(t *testing.T) {
	b := &fakeBackend{diffChanges: []BranchPathChange{
		{Path: "/work/new", Kind: "add", Type: "regular", Mount: "/"},
		{Path: "/work/old", Kind: "delete", Type: "regular", Mount: "/"},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"diff", "demo@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("diff status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "A /work/new\nD /work/old\n"; got != want {
		t.Fatalf("diff output=%q, want %q", got, want)
	}
	if b.processTarget != (selector{container: "demo", branch: "child"}) {
		t.Fatalf("diff target=%+v", b.processTarget)
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"diff", "--json", "demo@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("diff --json status=%d, stderr=%q", status, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"path": "/work/new"`) || !strings.Contains(stdout.String(), `"kind": "add"`) {
		t.Fatalf("diff JSON=%q", stdout.String())
	}
}

// A rootfs's new path of the image's is a change of it (C), as Docker's
// diff has it, and the image is read through no symbolic link.
func TestDiffChangeKindOfTheImagesPaths(t *testing.T) {
	root := t.TempDir()
	host := t.TempDir()
	for _, dir := range []string{"etc", "tmp", "usr/lib"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"etc/profile", "usr/lib/x"} {
		if err := os.WriteFile(filepath.Join(root, file), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(host, "secret"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, filepath.Join(root, "host")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		change    ttcvolume.PathChange
		imageRoot string
		want      string
	}{
		{change: ttcvolume.PathChange{Path: "/etc/profile", Kind: "add"}, imageRoot: root, want: "modify"},
		{change: ttcvolume.PathChange{Path: "/etc", Kind: "add"}, imageRoot: root, want: "modify"},
		{change: ttcvolume.PathChange{Path: "/tmp/d", Kind: "add"}, imageRoot: root, want: "add"},
		{change: ttcvolume.PathChange{Path: "/tmp/d/f", Kind: "add"}, imageRoot: root, want: "add"},
		{change: ttcvolume.PathChange{Path: "/etc/profile/x", Kind: "add"}, imageRoot: root, want: "add"},
		{change: ttcvolume.PathChange{Path: "/lib", Kind: "add"}, imageRoot: root, want: "modify"},
		{change: ttcvolume.PathChange{Path: "/lib/x", Kind: "add"}, imageRoot: root, want: "add"},
		{change: ttcvolume.PathChange{Path: "/host/secret", Kind: "add"}, imageRoot: root, want: "add"},
		{change: ttcvolume.PathChange{Path: "/etc/profile", Kind: "add"}, want: "add"},
		{change: ttcvolume.PathChange{Path: "/etc/profile", Kind: "add", Hidden: true}, imageRoot: root, want: "add"},
		{change: ttcvolume.PathChange{Path: "/etc/motd", Kind: "delete"}, imageRoot: root, want: "delete"},
		{change: ttcvolume.PathChange{Path: "/etc/profile", Kind: "delete"}, imageRoot: root, want: "delete"},
		{change: ttcvolume.PathChange{Path: "/etc/profile", Kind: "modify"}, imageRoot: root, want: "modify"},
	} {
		if got := diffChangeKind(test.change, test.imageRoot); got != test.want {
			t.Errorf("diffChangeKind(%+v, %q)=%q, want %q", test.change, test.imageRoot, got, test.want)
		}
	}
	info := ttcbundle.ContainerInfo{RootFS: root}
	if got := repositoryImageRoot(specutils.TTCVolumeRepository{Source: specutils.TTCRootfsUpperSource}, info); got != root {
		t.Errorf("the rootfs upper's image root is %q, want %q", got, root)
	}
	if got := repositoryImageRoot(specutils.TTCVolumeRepository{Source: "/data"}, info); got != "" {
		t.Errorf("a volume's repository has the image root %q", got)
	}
}

func TestSyntheticRootfsMountChange(t *testing.T) {
	spec := &specs.Spec{Mounts: []specs.Mount{
		{Destination: "/proc"},
		{Destination: "/data"},
		{Destination: "/etc/hostname"},
	}}
	tests := []struct {
		name            string
		repositoryMount string
		repositoryPath  string
		want            bool
	}{
		{name: "root entry", repositoryMount: "/", repositoryPath: "/", want: true},
		{name: "runtime proc mount", repositoryMount: "/", repositoryPath: "/proc", want: true},
		{name: "user data mount", repositoryMount: "/", repositoryPath: "/data/", want: true},
		{name: "ordinary rootfs path", repositoryMount: "/", repositoryPath: "/root", want: false},
		{name: "mounted repository root", repositoryMount: "/data", repositoryPath: "/", want: false},
		{name: "mounted repository child", repositoryMount: "/data", repositoryPath: "/file", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := syntheticRootfsMountChange(spec, test.repositoryMount, test.repositoryPath); got != test.want {
				t.Fatalf("syntheticRootfsMountChange(%q, %q) = %t, want %t", test.repositoryMount, test.repositoryPath, got, test.want)
			}
		})
	}
}

func TestParseExecSelectorRejectsInvalidValues(t *testing.T) {
	for _, value := range []string{"", "demo", "demo:", "demo:../bad", "demo@child:-bad"} {
		if _, err := parseExecSelector(value); err == nil {
			t.Errorf("parseExecSelector(%q) succeeded", value)
		}
	}
}

func TestExecForwardsProcessExitStatus(t *testing.T) {
	b := &fakeBackend{execStatus: 23}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"exec", "demo@main", "false"}, &stdout, &stderr, b); status != 23 {
		t.Fatalf("exec status=%d, want 23; stderr=%q", status, stderr.String())
	}
}

func TestInspect(t *testing.T) {
	b := &fakeBackend{inspectInfo: InspectInfo{
		ID: "demo", Name: "/demo", Image: "sha256:abc",
		State:  InspectState{Status: "running", Running: true},
		Config: InspectConfig{Image: "docker.io/library/busybox:latest"},
		TTC: TTCInspectInfo{Branches: []InspectBranch{{
			Metadata: Branch{ID: "main", State: "running"},
		}}},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"inspect", "demo"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("inspect status=%d, stderr=%q", status, stderr.String())
	}
	var infos []InspectInfo
	if err := json.Unmarshal(stdout.Bytes(), &infos); err != nil {
		t.Fatalf("decoding inspect output %q: %v", stdout.String(), err)
	}
	if len(infos) != 1 || infos[0].ID != "demo" || infos[0].State.Status != "running" || infos[0].Config.Image != "docker.io/library/busybox:latest" {
		t.Errorf("inspect output=%+v", infos)
	}

	stdout.Reset()
	if status := runCommand([]string{"inspect", "--format", `{{.Name}}|{{.State.Status}}|{{len .TTC.Branches}}`, "demo"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("formatted inspect status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "/demo|running|1\n"; got != want {
		t.Errorf("formatted inspect=%q, want %q", got, want)
	}

	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"inspect", "--fork-check", "demo"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("inspect accepted the removed --fork-check flag")
	}

	if status := runCommand([]string{"inspect", "--type", "network", "demo"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("inspect accepted unsupported object type")
	}
	if status := runCommand([]string{"inspect", "demo@main"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("inspect accepted branch selector")
	}
	if status := runCommand([]string{"inspect", "--format", "{{", "demo"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("inspect accepted invalid template")
	}
}

// An exec in a branch that does not run says which, by the name it was
// given, not by its family's ID.
func TestExecRefusalNamesTheBranchAsGiven(t *testing.T) {
	root := t.TempDir()
	info := ttcbundle.ContainerInfo{
		ID: strings.Repeat("ab", 32), Name: "web", State: "paused", BundleDir: t.TempDir(),
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "paused"}},
	}
	dir := filepath.Join(root, "containers", info.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(dir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{dataRoot: root}
	for _, target := range []selector{{container: "web", branch: "main"}, {container: "abab", branch: "main"}} {
		_, err := b.exec(execRequest{target: target, args: []string{"true"}})
		if want := fmt.Sprintf("cannot exec in branch %s: branch is paused", target); err == nil || err.Error() != want {
			t.Errorf("exec in %s: %v, want %q", target, err, want)
		}
	}
}

// Inspect shows no runtime of a remote fork, which is no container of the
// user's, and says it does not exist as it says of any other.
func TestInspectOfAPhysicalRuntimeSaysItDoesNotExist(t *testing.T) {
	root := t.TempDir()
	info := ttcbundle.ContainerInfo{
		ID: "fork-run", Name: "fork-run", State: "running", BundleDir: t.TempDir(),
		DistributedFamilyID: "family", DistributedPhysicalRuntime: true,
	}
	dir := filepath.Join(root, "containers", info.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(dir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{dataRoot: root}
	_, err := b.inspect("fork-run")
	var notFound *ttcbundle.NotFoundError
	if !errors.As(err, &notFound) || err.Error() != `container "fork-run" does not exist` || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("inspect of a physical runtime: %v, want that it does not exist", err)
	}
}

// As Docker's, inspect --size shows a container's SizeRw and SizeRootFs,
// of its default branch, which the rest of its state is of, and warns that
// other objects have none.
func TestInspectSizeShowsTheDefaultBranchs(t *testing.T) {
	family := func(name, state string, branches ...string) InspectInfo {
		info := InspectInfo{
			ID: name + "-id", Name: "/" + name, State: InspectState{Status: state},
			TTC: TTCInspectInfo{Container: ttcbundle.ContainerInfo{ImageSize: 1000}},
		}
		for _, branch := range branches {
			info.TTC.Branches = append(info.TTC.Branches, InspectBranch{Metadata: Branch{ID: branch, State: state}})
		}
		return info
	}
	b := &inspectTargetsBackend{
		fakeBackend: &fakeBackend{rootfsSizes: map[selector]uint64{
			{container: "web", branch: "main"}: 24, {container: "web", branch: "child"}: 99,
		}},
		containers: map[string]InspectInfo{
			"web": family("web", "running", "main", "child"), "old": family("old", "exited", "main"),
			"new": family("new", "created", "main"), "orphan": family("orphan", "running", "child"),
		},
		images:  map[string]ImageInspectInfo{"alpine": {ID: "sha256:a1"}},
		volumes: []ttcvolume.VolumeInfo{{ID: "vol-1", Name: "data"}},
	}
	format := "{{.Name}} {{.SizeRw}} {{.SizeRootFs}}"
	for _, test := range []struct {
		args           []string
		sizeErr        error
		stdout, stderr string
		sized          []selector
	}{
		{args: []string{"inspect", "-s", "-f", format, "web"}, stdout: "/web 24 1024\n", sized: []selector{{container: "web", branch: "main"}}},
		{args: []string{"container", "inspect", "-f", format, "web", "--size"}, stdout: "/web 24 1024\n", sized: []selector{{container: "web", branch: "main"}}},
		// TTC cannot tell the writable size of a branch that does not run.
		{args: []string{"inspect", "-s", "-f", format, "old"}, stdout: "/old <nil> 1000\n"},
		{args: []string{"inspect", "-s", "-f", format, "new"}, stdout: "/new 0 1000\n"},
		{args: []string{"inspect", "-s", "-f", format, "orphan"}, stdout: "/orphan <nil> 1000\n"},
		{args: []string{"inspect", "-f", format, "web"}, stdout: "/web <nil> <nil>\n"},
		{args: []string{"inspect", "-s", "-f", "{{.Id}}", "alpine"}, stdout: "sha256:a1\n", stderr: "WARNING: --size ignored for image\n"},
		{args: []string{"inspect", "-s", "-f", "{{.Name}}", "data"}, stdout: "data\n", stderr: "WARNING: --size ignored for volume\n"},
		{args: []string{"inspect", "-f", "{{.Id}}", "alpine"}, stdout: "sha256:a1\n"},
		// A container that cannot be sized is a failure, as one not found.
		{args: []string{"inspect", "-s", "-f", format, "web", "old"}, sizeErr: errors.New("sizing failed"), stdout: "/old <nil> 1000\n", stderr: "ttc: getting size for web@main: sizing failed\n", sized: []selector{{container: "web", branch: "main"}}},
	} {
		b.sizeCalls, b.sizeErr = nil, test.sizeErr
		var stdout, stderr bytes.Buffer
		status := runCommand(test.args, &stdout, &stderr, b)
		wantStatus := 0
		if strings.HasPrefix(test.stderr, "ttc:") {
			wantStatus = 1
		}
		if status != wantStatus || stdout.String() != test.stdout || stderr.String() != test.stderr || !reflect.DeepEqual(b.sizeCalls, test.sized) {
			t.Errorf("%q: status=%d, stdout=%q, stderr=%q, sized %v; want %d, %q, %q, %v", test.args, status, stdout.String(), stderr.String(), b.sizeCalls, wantStatus, test.stdout, test.stderr, test.sized)
		}
	}

	// Its JSON has them, and only then, as Docker's.
	b.sizeErr = nil
	for _, test := range []struct {
		args []string
		want map[string]any
	}{
		{args: []string{"inspect", "--size", "web", "old"}, want: map[string]any{"web-id": []any{24.0, 1024.0}, "old-id": []any{"absent", 1000.0}}},
		{args: []string{"inspect", "web"}, want: map[string]any{"web-id": []any{"absent", "absent"}}},
	} {
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%q: status=%d, stderr=%q", test.args, status, stderr.String())
		}
		var found []map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &found); err != nil {
			t.Fatalf("%q: %q, %v", test.args, stdout.String(), err)
		}
		got := map[string]any{}
		for _, object := range found {
			value := func(key string) any {
				if value, ok := object[key]; ok {
					return value
				}
				return "absent"
			}
			got[object["Id"].(string)] = []any{value("SizeRw"), value("SizeRootFs")}
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%q: sizes %v, want %v", test.args, got, test.want)
		}
	}
}

// Docker's formats' pad, truncate and title are TTC's formats' too.
func TestDockerTemplateFuncsAreDockers(t *testing.T) {
	for format, want := range map[string]string{
		`{{pad "ab" 1 2}}|{{pad "" 1 2}}`:                                  " ab  |",
		`{{truncate "abcdef" 3}}|{{truncate "ab" 3}}|{{truncate "abc" 3}}`: "abc|ab|abc",
		// As strings.Title's, a word follows an ASCII character but a
		// letter, digit or underscore, or another space.
		`{{title "hello_world foo-bar 1a é.x ǆx"}}`: "Hello_world Foo-Bar 1a É.X ǅx",
		`{{title "«a» b\u00a0c"}}`:                  "«a» B\u00a0C",
		`{{title ""}}`:                              "",
	} {
		var output bytes.Buffer
		tmpl, err := template.New("t").Funcs(dockerTemplateFuncs()).Parse(format)
		if err == nil {
			err = tmpl.Execute(&output, nil)
		}
		if err != nil || output.String() != want {
			t.Errorf("%s: %q, %v; want %q", format, output.String(), err, want)
		}
	}
	b := &fakeBackend{families: []Family{{
		ID: "id1", Name: "web", Image: "docker.io/library/alpine:3.20", State: "running",
		Branches: []Branch{{ID: "main", State: "running"}},
	}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"ps", "--format", "{{truncate .Image 3}}|{{title .State}}|{{pad .Names 1 1}}|"}, &stdout, &stderr, b); status != 0 || stdout.String() != "alp|Running| web@main |\n" {
		t.Errorf("ps format: status=%d, stdout=%q, stderr=%q", status, stdout.String(), stderr.String())
	}
}

// A template addresses every key of inspect's HostConfig, as Docker's
// templates address its typed HostConfig's every field.
func TestInspectHostConfigTemplateValuesHaveEveryKey(t *testing.T) {
	data, err := json.Marshal(InspectHostConfig{Tmpfs: map[string]string{"/tmp": ""}})
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	values := inspectHostConfigTemplateValues(InspectHostConfig{})
	for key := range keys {
		if _, ok := values[key]; !ok {
			t.Errorf("a template has no HostConfig.%s", key)
		}
	}
	for key := range values {
		if _, ok := keys[key]; !ok {
			t.Errorf("a template has HostConfig.%s, which the JSON has not", key)
		}
	}
}

// writeInspectFormat writes containers as inspect --format writes them.
func writeInspectFormat(w io.Writer, containers []InspectInfo, format string) error {
	inspector, err := newInspectWriter("inspect", format)
	if err != nil {
		return err
	}
	for _, info := range containers {
		inspector.addContainer(info)
	}
	return inspector.flush(w, io.Discard)
}

// writeImageInspectFormat writes images as image inspect --format writes
// them.
func writeImageInspectFormat(w io.Writer, images []ImageInspectInfo, format string) error {
	inspector, err := newInspectWriter("image inspect", format)
	if err != nil {
		return err
	}
	for _, info := range images {
		inspector.addImage(info)
	}
	return inspector.flush(w, io.Discard)
}

// inspectTargetsBackend is a fakeBackend whose inspects find only the
// containers, images and volumes it has, and fail as errs has it.
type inspectTargetsBackend struct {
	*fakeBackend
	containers map[string]InspectInfo
	images     map[string]ImageInspectInfo
	volumes    []ttcvolume.VolumeInfo
	errs       map[string]error
}

func (b *inspectTargetsBackend) inspect(name string) (InspectInfo, error) {
	if info, ok := b.containers[name]; ok {
		return info, nil
	}
	if err := b.errs["container "+name]; err != nil {
		return InspectInfo{}, err
	}
	return InspectInfo{}, &ttcbundle.NotFoundError{Identifier: name}
}

func (b *inspectTargetsBackend) inspectImage(identifier string) (ImageInspectInfo, error) {
	if info, ok := b.images[identifier]; ok {
		return info, nil
	}
	if err := b.errs["image "+identifier]; err != nil {
		return ImageInspectInfo{}, err
	}
	return ImageInspectInfo{}, fmt.Errorf("%w: %q", ttcimages.ErrNotFound, identifier)
}

func (b *inspectTargetsBackend) createVolume(name string) (ttcvolume.VolumeInfo, error) {
	return ttcvolume.VolumeInfo{}, errors.New("not here")
}

func (b *inspectTargetsBackend) listVolumes() ([]ttcvolume.VolumeInfo, error) {
	return b.volumes, b.errs["volumes"]
}

func (b *inspectTargetsBackend) removeVolume(name string, force bool) error {
	return errors.New("not here")
}

func (b *inspectTargetsBackend) volumeDriver() (string, error) {
	return "ttc-full-copy", nil
}

// As Docker's, an inspect of no type finds a container, else an image, else
// a volume, and one of a type finds an object of that type alone.
func TestInspectFindsObjectsOfEachType(t *testing.T) {
	b := &inspectTargetsBackend{
		fakeBackend: &fakeBackend{},
		containers: map[string]InspectInfo{
			"web": {ID: "web-id", Name: "/web"},
			"db":  {ID: "db-id", Name: "/db"},
		},
		images: map[string]ImageInspectInfo{
			"alpine":           {ID: "sha256:a1", OS: "linux"},
			"alpine:3.20":      {ID: "sha256:a1", OS: "linux"},
			"alpine@sha256:a1": {ID: "sha256:a1", OS: "linux"},
			"web":              {ID: "sha256:w1", OS: "linux"},
			"data":             {ID: "sha256:d1", OS: "linux"},
		},
		volumes: []ttcvolume.VolumeInfo{
			{ID: "vol-1", Name: "data"}, {ID: "vol-2", Name: "web"}, {ID: "vol-3", Name: "cache"},
		},
		errs: map[string]error{
			"container odd": errors.New(`container name "odd" is ambiguous`),
			"image odd":     errors.New("not to be looked for"),
			"image broken":  errors.New("reading the image catalog: I/O error"),
			// The store's words for names no container can have.
			"container alpine:3.20": &ttcbundle.InvalidNameError{Kind: "container", Name: "alpine:3.20"},
			"container nosuch:1":    &ttcbundle.InvalidNameError{Kind: "container", Name: "nosuch:1"},
		},
	}
	for _, test := range []struct {
		args           []string
		stdout, stderr string
	}{
		{args: []string{"inspect", "-f", "{{.Id}}", "web", "db"}, stdout: "web-id\ndb-id\n"},
		{args: []string{"inspect", "-f", "{{.Id}} {{.Os}}", "alpine", "alpine@sha256:a1"}, stdout: "sha256:a1 linux\nsha256:a1 linux\n"},
		{args: []string{"inspect", "-f", "{{.Name}} {{.Driver}}", "cache", "vol-3"}, stdout: "cache ttc-full-copy\ncache ttc-full-copy\n"},
		// A container comes before an image, and an image before a volume.
		{args: []string{"inspect", "-f", "{{.Id}}", "data"}, stdout: "sha256:d1\n"},
		{args: []string{"inspect", "--type", "container", "-f", "{{.Id}}", "web"}, stdout: "web-id\n"},
		{args: []string{"inspect", "--type", "image", "-f", "{{.Id}}", "web"}, stdout: "sha256:w1\n"},
		{args: []string{"inspect", "--type", "volume", "-f", "{{.Name}} {{.TTC.ID}}", "web"}, stdout: "web vol-2\n"},
		{args: []string{"inspect", "--type=volume", "-f", "{{.Name}}", "data"}, stdout: "data\n"},
		// What a type does not have is not found, whatever another has.
		{args: []string{"inspect", "--type", "container", "-f", "{{.Id}}", "alpine", "cache"}, stdout: "\n", stderr: "ttc: container \"alpine\" does not exist\nttc: container \"cache\" does not exist\n"},
		{args: []string{"inspect", "--type", "image", "-f", "{{.Id}}", "db", "cache"}, stdout: "\n", stderr: "ttc: image not found: \"db\"\nttc: image not found: \"cache\"\n"},
		{args: []string{"inspect", "--type", "volume", "-f", "{{.Name}}", "db", "alpine"}, stdout: "\n", stderr: "ttc: volume \"db\" does not exist\nttc: volume \"alpine\" does not exist\n"},
		{args: []string{"inspect", "-f", "{{.Id}}", "nosuch", "web"}, stdout: "web-id\n", stderr: "ttc: no such object: nosuch\n"},
		{args: []string{"inspect", "nosuch"}, stdout: "[]\n", stderr: "ttc: no such object: nosuch\n"},
		// A name no container can have, an image's reference with its tag,
		// is looked for among images and volumes, and a container inspect
		// says why it names no container.
		{args: []string{"inspect", "-f", "{{.Id}} {{.Os}}", "alpine:3.20", "nosuch:1"}, stdout: "sha256:a1 linux\n", stderr: "ttc: no such object: nosuch:1\n"},
		{args: []string{"container", "inspect", "alpine:3.20"}, stdout: "[]\n", stderr: "ttc: invalid container name \"alpine:3.20\"\n"},
		// A failure but a container's or an image's absence is the
		// object's.
		{args: []string{"inspect", "-f", "{{.Id}}", "odd", "broken", "web"}, stdout: "web-id\n", stderr: "ttc: container name \"odd\" is ambiguous\nttc: reading the image catalog: I/O error\n"},
		// A branch's selector names no object, but a digest reference
		// names an image.
		{args: []string{"inspect", "-f", "{{.Id}}", "web@main", "nosuch@sha256:a1"}, stdout: "\n", stderr: "ttc: inspect accepts container families, not branch selector \"web@main\"\nttc: no such object: nosuch@sha256:a1\n"},
		{args: []string{"inspect", "--type", "container", "alpine@sha256:a1"}, stdout: "[]\n", stderr: "ttc: inspect accepts container families, not branch selector \"alpine@sha256:a1\"\n"},
		{args: []string{"inspect", "--type", "bogus", "web"}, stderr: "ttc: inspect type \"bogus\" is not supported; use container, image or volume\n"},
		// container inspect inspects containers alone.
		{args: []string{"container", "inspect", "-f", "{{.Id}}", "web", "alpine"}, stdout: "web-id\n", stderr: "ttc: container \"alpine\" does not exist\n"},
		{args: []string{"container", "inspect", "--type", "image", "alpine"}, stderr: "ttc: container inspect inspects containers alone, not type \"image\"\n"},
	} {
		var stdout, stderr bytes.Buffer
		status := runCommand(test.args, &stdout, &stderr, b)
		if wantStatus := map[bool]int{false: 0, true: 1}[test.stderr != ""]; status != wantStatus || stdout.String() != test.stdout || stderr.String() != test.stderr {
			t.Errorf("%q: status=%d, stdout=%q, stderr=%q; want %d, %q, %q", test.args, status, stdout.String(), stderr.String(), wantStatus, test.stdout, test.stderr)
		}
	}

	// Its JSON has each object as its own inspect shows it.
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"inspect", "web", "alpine", "cache"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("inspect of each type: status=%d, stderr=%q", status, stderr.String())
	}
	var found []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &found); err != nil || len(found) != 3 {
		t.Fatalf("inspect of each type: %q, %v", stdout.String(), err)
	}
	if found[0]["Id"] != "web-id" || found[1]["Id"] != "sha256:a1" || found[2]["Name"] != "cache" || found[2]["Scope"] != "local" {
		t.Errorf("inspect of each type: %v", found)
	}

	// Its completion offers the volumes too.
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"_complete", "inspect", ""}, &stdout, &stderr, b); status != 0 || !slices.Contains(strings.Fields(stdout.String()), "cache") {
		t.Errorf("inspect completion: status=%d, %q, want the volumes", status, stdout.String())
	}

	// A backend without volumes finds none, but says so to an inspect of
	// them.
	plain := &fakeBackend{err: &ttcbundle.NotFoundError{Identifier: "x"}}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"inspect", "--type", "volume", "x"}, &stdout, &stderr, plain); status != 1 || stderr.String() != "ttc: volume commands are not supported by this backend\n" {
		t.Errorf("volume inspect of a backend without volumes: status=%d, stderr=%q", status, stderr.String())
	}
}

// As Docker's, an inspect shows the objects it finds, then says which it
// does not find and which its format fails on, and fails.
func TestInspectShowsWhatItFindsAndReportsTheRest(t *testing.T) {
	b := &inspectTargetsBackend{
		fakeBackend: &fakeBackend{},
		containers: map[string]InspectInfo{
			"web": {ID: "web-id", Name: "/web", State: InspectState{Status: "running", Running: true}},
			"db":  {ID: "db-id", Name: "/db", State: InspectState{Status: "exited"}},
		},
		images: map[string]ImageInspectInfo{"alpine": {ID: "sha256:a1", RepoTags: []string{"alpine:3.20"}}},
	}
	missing := func(names ...string) string {
		var lines strings.Builder
		for _, name := range names {
			fmt.Fprintf(&lines, "ttc: no such object: %s\n", name)
		}
		return lines.String()
	}
	// formatFailure is the failure of format on an object, by its template
	// values.
	formatFailure := func(command, format string, values any) string {
		t.Helper()
		tmpl := template.Must(template.New(command).Funcs(dockerTemplateFuncs()).Parse(format))
		err := tmpl.Execute(io.Discard, values)
		if err == nil {
			t.Fatalf("format %q does not fail", format)
		}
		return fmt.Sprintf("ttc: executing %s format: %v\n", command, err)
	}
	failsOnDB := `{{if eq .Name "/web"}}{{.Name}}{{else}}{{.State.Nosuch}}{{end}}`
	dbFailure := formatFailure("inspect", failsOnDB, inspectTemplateValuesFor(b.containers["db"]))
	imageValues, err := imageInspectTemplateValues(b.images["alpine"])
	if err != nil {
		t.Fatal(err)
	}
	imageFailure := formatFailure("image inspect", "{{index .RepoTags 1}}", imageValues)
	for _, test := range []struct {
		args           []string
		stdout, stderr string
		status         int
	}{
		{args: []string{"inspect", "nosuch"}, stdout: "[]\n", stderr: missing("nosuch"), status: 1},
		{args: []string{"inspect", "--format", "json", "nosuch"}, stdout: "[]\n", stderr: missing("nosuch"), status: 1},
		{args: []string{"inspect", "-f", "{{.Name}}", "nosuch", "gone"}, stdout: "\n", stderr: missing("nosuch", "gone"), status: 1},
		{args: []string{"inspect", "-f", "{{.State.Status}}", "web", "nosuch", "db"}, stdout: "running\nexited\n", stderr: missing("nosuch"), status: 1},
		{args: []string{"inspect", "-f", "{{.ID}}", "nosuch", "web", "gone"}, stdout: "web-id\n", stderr: missing("nosuch", "gone"), status: 1},
		{args: []string{"inspect", "--format", "json", "web", "nosuch"}, stdout: "[{\"Id\":\"web-id\",", stderr: missing("nosuch"), status: 1},
		// Each object's output ends with a newline of its own.
		{args: []string{"inspect", "-f", `{{.Name}}{{"\n"}}`, "web", "db"}, stdout: "/web\n\n/db\n\n"},
		{args: []string{"inspect", "-f", "{{if false}}x{{end}}", "web", "db"}, stdout: "\n\n"},
		// The format failing on one does not keep the others from being shown.
		{args: []string{"inspect", "-f", failsOnDB, "db", "nosuch", "web"}, stdout: "/web\n", stderr: dbFailure + missing("nosuch"), status: 1},
		{args: []string{"inspect", "-f", failsOnDB, "db"}, stdout: "\n", stderr: dbFailure, status: 1},
		{args: []string{"inspect", "web@main", "db", "-f", "{{.Name}}"}, stdout: "/db\n", stderr: "ttc: inspect accepts container families, not branch selector \"web@main\"\n", status: 1},
		{args: []string{"inspect", "web", "-f", "{{.Name}}", "--", "db"}, stdout: "/web\n/db\n"},
		{args: []string{"image", "inspect", "nosuch", "alpine", "gone"}, stdout: "[\n    {\n        \"Id\": \"sha256:a1\",", stderr: "ttc: image not found: \"nosuch\"\nttc: image not found: \"gone\"\n", status: 1},
		{args: []string{"image", "inspect", "-f", "{{.Id}}", "nosuch", "alpine"}, stdout: "sha256:a1\n", stderr: "ttc: image not found: \"nosuch\"\n", status: 1},
		{args: []string{"image", "inspect", "-f", "{{.Id}}", "nosuch"}, stdout: "\n", stderr: "ttc: image not found: \"nosuch\"\n", status: 1},
		{args: []string{"image", "inspect", "-f", "{{.Id}}{{\"\\n\"}}", "alpine"}, stdout: "sha256:a1\n\n"},
		{args: []string{"image", "inspect", "-f", "{{index .RepoTags 1}}", "alpine", "nosuch"}, stdout: "\n", stderr: imageFailure + "ttc: image not found: \"nosuch\"\n", status: 1},
	} {
		var stdout, stderr bytes.Buffer
		status := runCommand(test.args, &stdout, &stderr, b)
		if status != test.status || !strings.HasPrefix(stdout.String(), test.stdout) || stderr.String() != test.stderr {
			t.Errorf("%q: status=%d, stdout=%q, stderr=%q; want %d, %q..., %q", test.args, status, stdout.String(), stderr.String(), test.status, test.stdout, test.stderr)
		}
		if test.stdout == "[]\n" || !strings.HasPrefix(test.stdout, "[") {
			if stdout.String() != test.stdout {
				t.Errorf("%q: stdout=%q, want %q", test.args, stdout.String(), test.stdout)
			}
			continue
		}
		var found []map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &found); err != nil || len(found) != 1 {
			t.Errorf("%q: stdout=%q holds %d objects (%v), want 1", test.args, stdout.String(), len(found), err)
		}
	}
}

func TestPublishedPortStateUsesActiveRoot(t *testing.T) {
	shared := t.TempDir()
	local := t.TempDir()
	backend := &runtimeBackend{dataRoot: shared, localRoot: local}
	binding := ttcbundle.PortBinding{HostIP: "127.0.0.1", HostPort: 18080, ContainerPort: 80, Protocol: "tcp"}
	lockPath, logPath := portSidecarPaths(backend.activeDataRoot(), "container", binding)
	for _, path := range []string{lockPath, logPath} {
		if !strings.HasPrefix(path, local+string(os.PathSeparator)) {
			t.Fatalf("sidecar path %q is not below active root %q", path, local)
		}
		if strings.HasPrefix(path, shared+string(os.PathSeparator)) {
			t.Fatalf("sidecar path %q leaked into shared root %q", path, shared)
		}
	}
}

// TestBuildInspectInfoOmitsDaemonEnv checks that inspect's Config.Env, as
// Docker's, leaves out the variables that the daemon's defaults give, which
// a container made before they were recorded still shows.
func TestBuildInspectInfoOmitsDaemonEnv(t *testing.T) {
	container := ttcbundle.ContainerInfo{ID: "demo-id", Name: "demo", State: "running"}
	env := []string{"PATH=/image", "HOSTNAME=demo", "TERM=xterm", "A=1"}
	spec := &specs.Spec{
		Process:     &specs.Process{Args: []string{"sh"}, Env: env},
		Annotations: map[string]string{ttcbundle.DaemonEnvAnnotation: `["HOSTNAME","TERM"]`},
	}
	if got, want := buildInspectInfo(container, spec, nil, "").Config.Env, []string{"PATH=/image", "A=1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Config.Env=%q, want %q", got, want)
	}
	if got := spec.Process.Env; !reflect.DeepEqual(got, []string{"PATH=/image", "HOSTNAME=demo", "TERM=xterm", "A=1"}) {
		t.Errorf("inspect changed the spec's environment to %q", got)
	}
	spec.Annotations = nil
	if got := buildInspectInfo(container, spec, nil, "").Config.Env; !reflect.DeepEqual(got, env) {
		t.Errorf("Config.Env without the annotation=%q, want %q", got, env)
	}
}

// TestInspectConfigKeepsADeclaredStopTimeout checks that run and create
// declare the stop timeout of --stop-timeout, and only of it, and that
// inspect shows the one that the spec records in Config, as Docker's does,
// for a template too, and leaves Config without one for a run that gave none.
func TestInspectConfigKeepsADeclaredStopTimeout(t *testing.T) {
	seconds := func(value int) *int { return &value }
	for _, command := range []string{"run", "create"} {
		for _, test := range []struct {
			args     []string
			timeout  int
			declared *int
		}{
			{nil, ttcbundle.DefaultStopTimeoutSeconds, nil},
			{[]string{"--stop-timeout", "7"}, 7, seconds(7)},
			{[]string{"--stop-timeout=10"}, 10, seconds(10)},
		} {
			b := &fakeBackend{containerID: strings.Repeat("b", 64)}
			var stdout, stderr bytes.Buffer
			args := append(append([]string{command}, test.args...), "busybox")
			if status := runCommand(args, &stdout, &stderr, b); status != 0 {
				t.Fatalf("%q: status=%d, stderr=%q", args, status, stderr.String())
			}
			if b.runRequest.stopTimeout != test.timeout || !reflect.DeepEqual(b.runRequest.declaredStopTimeout, test.declared) {
				t.Errorf("%q: stop timeout %d, declared %v, want %d and %v", args, b.runRequest.stopTimeout, b.runRequest.declaredStopTimeout, test.timeout, test.declared)
			}
		}
	}

	stopTimeout := 7
	container := ttcbundle.ContainerInfo{ID: strings.Repeat("c", 64), Name: "demo", State: "running", StopSignal: "SIGUSR1", StopTimeout: &stopTimeout}
	spec := &specs.Spec{
		Process: &specs.Process{Args: []string{"sh"}},
		Annotations: map[string]string{
			ttcbundle.ConfigStopSignalAnnotation:  "SIGUSR1",
			ttcbundle.ConfigStopTimeoutAnnotation: "7",
		},
	}
	info := buildInspectInfo(container, spec, nil, "")
	if info.Config.StopTimeout == nil || *info.Config.StopTimeout != 7 {
		t.Errorf("Config.StopTimeout=%v, want 7", info.Config.StopTimeout)
	}
	inspector, err := newInspectWriter("inspect", "{{.Config.StopSignal}} {{.Config.StopTimeout}} {{json .Config.StopTimeout}}")
	if err != nil {
		t.Fatalf("newInspectWriter: %v", err)
	}
	inspector.addContainer(info)
	var stdout, stderr bytes.Buffer
	if err := inspector.flush(&stdout, &stderr); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got, want := stdout.String(), "SIGUSR1 7 7\n"; got != want {
		t.Errorf("formatted inspect=%q, want %q", got, want)
	}

	// A run that gave no stop timeout, as one made before Config kept it,
	// has none in Config, and the one that applies in HostConfig.
	delete(spec.Annotations, ttcbundle.ConfigStopTimeoutAnnotation)
	info = buildInspectInfo(container, spec, nil, "")
	if info.Config.StopTimeout != nil {
		t.Errorf("Config.StopTimeout=%d, want none", *info.Config.StopTimeout)
	}
	if info.HostConfig.StopTimeout == nil || *info.HostConfig.StopTimeout != 7 {
		t.Errorf("HostConfig.StopTimeout=%v, want 7", info.HostConfig.StopTimeout)
	}
	data, err := json.Marshal(info.Config)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(data), "StopTimeout") {
		t.Errorf("JSON Config of a run without a stop timeout: %s", data)
	}
}

// Inspect shows the streams that a run attached, as Docker's Config does: a
// detached run's none, and else its output streams and, with -i, its input,
// which closes once its attachment ends (StdinOnce). A container made before
// TTC recorded them shows what it showed before.
func TestInspectConfigShowsTheStreamsARunAttached(t *testing.T) {
	const format = "{{.Config.AttachStdin}} {{.Config.AttachStdout}} {{.Config.AttachStderr}} {{.Config.OpenStdin}} {{.Config.StdinOnce}}"
	inspect := func(container ttcbundle.ContainerInfo, spec *specs.Spec) string {
		t.Helper()
		inspector, err := newInspectWriter("inspect", format)
		if err != nil {
			t.Fatalf("newInspectWriter: %v", err)
		}
		inspector.addContainer(buildInspectInfo(container, spec, nil, ""))
		var stdout, stderr bytes.Buffer
		if err := inspector.flush(&stdout, &stderr); err != nil {
			t.Fatalf("flush: %v", err)
		}
		return strings.TrimSuffix(stdout.String(), "\n")
	}
	// Docker 29.10.2's, of each.
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"run"}, "false true true false false"},
		{[]string{"run", "-i"}, "true true true true true"},
		{[]string{"run", "-d"}, "false false false false false"},
		{[]string{"run", "-d", "-i"}, "false false false true false"},
		{[]string{"run", "-dit"}, "false false false true false"},
		{[]string{"create"}, "false true true false false"},
		{[]string{"create", "-i"}, "true true true true true"},
		{[]string{"create", "-it"}, "true true true true true"},
		{[]string{"run", "-a", "stdout"}, "false true false false false"},
		{[]string{"run", "-a", "STDOUT", "-a", "Stderr"}, "false true true false false"},
		{[]string{"run", "--attach=stderr"}, "false false true false false"},
		{[]string{"run", "-i", "-a", "stderr"}, "true false true true true"},
		{[]string{"run", "-a", "stdin", "-a", "stdout"}, "true true false false false"},
		{[]string{"create", "-a", "stdout", "-i"}, "true true false true true"},
		{[]string{"create", "-a", "stdin"}, "true false false false false"},
	} {
		b := &fakeBackend{containerID: strings.Repeat("b", 64)}
		var stdout, stderr bytes.Buffer
		args := append(append([]string(nil), test.args...), "busybox")
		if status := runCommand(args, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%q: status=%d, stderr=%q", args, status, stderr.String())
		}
		streams := b.runRequest.attachedStreams()
		container := ttcbundle.ContainerInfo{ID: strings.Repeat("c", 64), Name: "demo", State: "created", OpenStdin: b.runRequest.interactive}
		spec := &specs.Spec{
			Process:     &specs.Process{Args: []string{"sh"}, Terminal: b.runRequest.terminal},
			Annotations: map[string]string{ttcbundle.ConfigAttachAnnotation: streams.String()},
		}
		if got := inspect(container, spec); got != test.want {
			t.Errorf("%q: %s=%q, want %q", args, format, got, test.want)
		}
	}

	// A container made before TTC recorded them.
	for _, openStdin := range []bool{false, true} {
		container := ttcbundle.ContainerInfo{ID: strings.Repeat("c", 64), Name: "demo", State: "created", OpenStdin: openStdin}
		spec := &specs.Spec{Process: &specs.Process{Args: []string{"sh"}}}
		want := fmt.Sprintf("%t true true %t false", openStdin, openStdin)
		if got := inspect(container, spec); got != want {
			t.Errorf("unrecorded, OpenStdin %t: %q, want %q", openStdin, got, want)
		}
	}
}

// Run and create take Docker's --attach: STDIN, STDOUT or STDERR, in any
// case and as often as given, refusing other streams with 125. Run refuses it
// with --detach, as Docker 29's does: with 1, before it makes anything.
func TestRunAndCreateTakeDockersAttach(t *testing.T) {
	for _, test := range []struct {
		args   []string
		status int
		want   string
	}{
		{[]string{"run", "-a", "foo", "busybox"}, 125, "valid streams are STDIN, STDOUT and STDERR"},
		{[]string{"run", "-a", "", "busybox"}, 125, "valid streams are STDIN, STDOUT and STDERR"},
		{[]string{"create", "--attach", "tty", "busybox"}, 125, "valid streams are STDIN, STDOUT and STDERR"},
		{[]string{"run", "-d", "-a", "stdout", "busybox"}, 1, "ttc: conflicting options: cannot specify both --attach and --detach\n"},
		{[]string{"run", "-dit", "--attach=stdin", "busybox"}, 1, "ttc: conflicting options: cannot specify both --attach and --detach\n"},
	} {
		b := &fakeBackend{containerID: strings.Repeat("b", 64)}
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != test.status {
			t.Errorf("%q: status=%d, want %d; stderr=%q", test.args, status, test.status, stderr.String())
		}
		if !strings.Contains(stderr.String(), test.want) {
			t.Errorf("%q: stderr=%q, want %q", test.args, stderr.String(), test.want)
		}
		if b.runRequest.reference != "" {
			t.Errorf("%q: reached the backend with %+v", test.args, b.runRequest)
		}
	}

	b := &fakeBackend{containerID: strings.Repeat("b", 64)}
	var stdout, stderr bytes.Buffer
	args := []string{"run", "-a", "STDOUT", "--attach", "Stderr", "-a=stdout", "busybox", "-a", "x"}
	if status := runCommand(args, &stdout, &stderr, b); status != 0 {
		t.Fatalf("%q: status=%d, stderr=%q", args, status, stderr.String())
	}
	if got, want := b.runRequest.attach, []string{"stdout", "stderr", "stdout"}; !slices.Equal(got, want) {
		t.Errorf("%q: attach %q, want %q", args, got, want)
	}
	if got, want := b.runRequest.args, []string{"-a", "x"}; !slices.Equal(got, want) {
		t.Errorf("%q: guest command %q, want %q", args, got, want)
	}
}

// Inspect shows capabilities as Docker's HostConfig does: with CAP_, and ALL
// as it is.
func TestDockerCapabilities(t *testing.T) {
	for _, test := range []struct {
		kept, want []string
	}{
		{nil, nil},
		{[]string{}, []string{}},
		{[]string{"ALL"}, []string{"ALL"}},
		{[]string{"NET_ADMIN", "ALL", "CHOWN"}, []string{"CAP_NET_ADMIN", "ALL", "CAP_CHOWN"}},
		{[]string{"CAP_SYS_PTRACE"}, []string{"CAP_SYS_PTRACE"}},
	} {
		if got := dockerCapabilities(test.kept); !reflect.DeepEqual(got, test.want) {
			t.Errorf("dockerCapabilities(%#v)=%#v, want %#v", test.kept, got, test.want)
		}
	}
}

func TestBuildInspectInfo(t *testing.T) {
	containerID := strings.Repeat("c", 64)
	created := time.Date(2026, 7, 17, 1, 2, 3, 4, time.UTC)
	started := created.Add(time.Second)
	exit := 23
	stopTimeout := 4
	pidsLimit := int64(23)
	memoryLimit := int64(256 * 1024 * 1024)
	nanoCPUs := int64(1_500_000_000)
	cpuShares := uint64(512)
	cpuPeriod := uint64(100000)
	cpuQuota := int64(150000)
	shmSize := int64(32 * 1024 * 1024)
	groupAdd := []string{"wheel", "4242"}
	capAdd := []string{"SYS_ADMIN"}
	capDrop := []string{"NET_RAW"}
	ulimits := []ttcbundle.Ulimit{{Name: "core", Soft: 0, Hard: 0}, {Name: "nofile", Soft: 64, Hard: 128}}
	extraHosts := []string{"db:192.0.2.10", "v6:2001:db8::10"}
	dns := []string{"203.0.113.53"}
	dnsSearch := []string{"example.test"}
	dnsOptions := []string{"ndots:2", "rotate"}
	container := ttcbundle.ContainerInfo{
		ID: containerID, Name: "demo", Reference: "docker.io/library/alpine:3.20", Digest: "sha256:abc", Platform: "linux/amd64",
		RootFS: "/roots/alpine", NetworkMode: "host", LogDriver: "json-file", ConsoleLogMaxBytes: 65536, ConsoleLogMaxFiles: 3, AutoRemove: true, StopSignal: "SIGUSR1", StopTimeout: &stopTimeout, PidsLimit: &pidsLimit, MemoryLimit: &memoryLimit, NanoCPUs: &nanoCPUs, CPUShares: &cpuShares, CPUPeriod: &cpuPeriod, CPUQuota: &cpuQuota, ShmSize: &shmSize, GroupAdd: groupAdd, CapAdd: capAdd, CapDrop: capDrop, Ulimits: ulimits, ExtraHosts: extraHosts, DNS: dns, DNSSearch: dnsSearch, DNSOptions: dnsOptions, State: "running", ExitStatus: &exit, CreatedAt: created, StartedAt: &started,
	}
	spec := &specs.Spec{
		Root: &specs.Root{Readonly: true},
		Process: &specs.Process{
			Args: []string{"/bin/sh", "-c", "sleep 10"}, Env: []string{"A=1"}, Cwd: "/work",
			User: specs.User{UID: 123, GID: 456},
		},
		Mounts: []specs.Mount{
			{Type: "proc", Source: "proc", Destination: "/proc"},
			{Type: "bind", Source: "/host/data", Destination: "/data", Options: []string{"rbind", "ro"}},
			{Type: "bind", Source: "/state/network/hosts", Destination: "/etc/hosts", Options: []string{"rbind", "ro"}},
			{Type: "tmpfs", Source: "tmpfs", Destination: "/scratch", Options: []string{"rw", "mode=0700", "size=1m"}},
			{Type: "tmpfs", Source: "tmpfs", Destination: "/worktmp", Options: []string{"rw", "size=2097152", "mode=0750"}},
			{Type: "proc", Source: "proc", Destination: "/alt-proc", Options: []string{"ro", "nosuid", "nodev", "noexec"}},
			{Type: "sysfs", Source: "sysfs", Destination: "/alt-sys", Options: []string{"ro", "nosuid", "nodev", "noexec"}},
		},
		Hostname: "custom-host",
		Annotations: map[string]string{
			"dev.timetravelcontainer.config.entrypoint": `["/bin/sh"]`,
			"dev.timetravelcontainer.config.cmd":        `["-c","sleep 10"]`,
			"dev.timetravelcontainer.config.user":       "app",
			"dev.timetravelcontainer.config.labels":     `{"suite":"ttc"}`,
			"dev.timetravelcontainer.config.tmpfs":      `{"/scratch":"mode=0700,size=1m"}`,
			ttcbundle.InternalMountsAnnotation:          `["/etc/hosts"]`,
		},
	}
	family := &Family{ID: containerID, Name: "demo", State: "running", SandboxPID: 4321, Branches: []Branch{
		{ID: "child", ParentID: "main", State: "running"},
		{ID: "main", State: "paused"},
	}}
	info := buildInspectInfo(container, spec, family, "")
	if info.ID != containerID || info.Name != "/demo" || info.Path != "/bin/sh" || !reflect.DeepEqual(info.Args, []string{"-c", "sleep 10"}) {
		t.Errorf("identity/process view=%+v", info)
	}
	if info.State.Status != "paused" || !info.State.Running || !info.State.Paused || info.State.Pid != 4321 || info.State.ExitCode != 23 {
		t.Errorf("state=%+v", info.State)
	}
	if info.Config.Hostname != "custom-host" || info.Config.User != "app" || info.Config.WorkingDir != "/work" || info.Config.Image != "alpine:3.20" {
		t.Errorf("config=%+v", info.Config)
	}
	if !reflect.DeepEqual(info.Config.Entrypoint, []string{"/bin/sh"}) || !reflect.DeepEqual(info.Config.Cmd, []string{"-c", "sleep 10"}) || info.Config.Labels["suite"] != "ttc" {
		t.Errorf("Docker config reconstruction=%+v", info.Config)
	}
	if len(info.Mounts) != 4 || info.Mounts[0].Type != "bind" || info.Mounts[0].RW || info.Mounts[1].Type != "tmpfs" || !info.Mounts[1].RW || info.Mounts[2].Type != "proc" || info.Mounts[2].RW || info.Mounts[3].Type != "sysfs" || info.Mounts[3].RW {
		t.Errorf("mounts=%+v", info.Mounts)
	}
	if got := info.TTC.ExternalViews; len(got) != 1 || got[0].Source != "/host/data" || got[0].Destination != "/data" || !got[0].Readonly || got[0].Semantics != "shared-external-view" {
		t.Errorf("external views=%+v", got)
	}

	if got := info.HostConfig.Binds; !reflect.DeepEqual(got, []string{"/host/data:/data:ro"}) {
		t.Errorf("binds=%q", got)
	}
	if got := info.HostConfig.Tmpfs["/scratch"]; got != "mode=0700,size=1m" {
		t.Errorf("tmpfs inspect option=%q", got)
	}
	if !info.HostConfig.ReadonlyRootfs {
		t.Error("inspect omitted read-only rootfs policy")
	}
	// A container made before cgroup v2 shares the sandbox's cgroup
	// namespace; one made since has its own.
	if got := info.HostConfig.CgroupnsMode; got != "host" {
		t.Errorf("cgroup namespace mode of a cgroup v1 container=%q, want host", got)
	}
	cgroupV2 := container
	cgroupV2.CgroupV2 = true
	if got := buildInspectInfo(cgroupV2, spec, family, "").HostConfig.CgroupnsMode; got != "private" {
		t.Errorf("cgroup namespace mode of a cgroup v2 container=%q, want private", got)
	}
	if info.Config.StopSignal != "SIGUSR1" || info.HostConfig.StopTimeout == nil || *info.HostConfig.StopTimeout != 4 {
		t.Errorf("inspect stop policy=(%q, %v), want (SIGUSR1, 4)", info.Config.StopSignal, info.HostConfig.StopTimeout)
	}
	if info.HostConfig.PidsLimit == nil || *info.HostConfig.PidsLimit != pidsLimit {
		t.Errorf("inspect pids limit=%v, want %d", info.HostConfig.PidsLimit, pidsLimit)
	}
	if info.HostConfig.Memory != memoryLimit || info.HostConfig.NanoCPUs != nanoCPUs || info.HostConfig.CPUShares != cpuShares || info.HostConfig.CPUPeriod != cpuPeriod || info.HostConfig.CPUQuota != cpuQuota {
		t.Errorf("inspect resources=%+v", info.HostConfig)
	}
	// Docker's shows capabilities as CAP_ names.
	if !reflect.DeepEqual(info.HostConfig.GroupAdd, groupAdd) || !reflect.DeepEqual(info.HostConfig.CapAdd, []string{"CAP_SYS_ADMIN"}) || !reflect.DeepEqual(info.HostConfig.CapDrop, []string{"CAP_NET_RAW"}) {
		t.Errorf("inspect groups/capabilities=(%q, %q, %q)", info.HostConfig.GroupAdd, info.HostConfig.CapAdd, info.HostConfig.CapDrop)
	}
	if info.HostConfig.ShmSize != shmSize {
		t.Errorf("inspect shared memory size=%d, want %d", info.HostConfig.ShmSize, shmSize)
	}
	if !reflect.DeepEqual(info.HostConfig.Ulimits, ulimits) {
		t.Errorf("inspect ulimits=%+v, want %+v", info.HostConfig.Ulimits, ulimits)
	}
	if !info.HostConfig.AutoRemove {
		t.Error("inspect omitted auto-remove policy")
	}
	if info.HostConfig.LogConfig.Type != "json-file" || info.HostConfig.LogConfig.Config["max-size"] != "65536" || info.HostConfig.LogConfig.Config["max-file"] != "3" {
		t.Errorf("log config=%+v", info.HostConfig.LogConfig)
	}
	if info.HostConfig.NetworkMode != "host" {
		t.Errorf("network mode=%q, want host", info.HostConfig.NetworkMode)
	}
	if !reflect.DeepEqual(info.HostConfig.ExtraHosts, extraHosts) || !reflect.DeepEqual(info.HostConfig.DNS, dns) || !reflect.DeepEqual(info.HostConfig.DNSSearch, dnsSearch) || !reflect.DeepEqual(info.HostConfig.DNSOptions, dnsOptions) {
		t.Errorf("inspect network configuration=(%q, %q, %q, %q)", info.HostConfig.ExtraHosts, info.HostConfig.DNS, info.HostConfig.DNSSearch, info.HostConfig.DNSOptions)
	}
	var networkTemplate bytes.Buffer
	if err := writeInspectFormat(&networkTemplate, []InspectInfo{info}, `{{index .HostConfig.Dns 0}}|{{index .HostConfig.DnsSearch 0}}|{{index .HostConfig.DnsOptions 0}}|{{.HostConfig.ShmSize}}`); err != nil {
		t.Fatalf("Docker DNS inspect template: %v", err)
	}
	if got, want := networkTemplate.String(), "203.0.113.53|example.test|ndots:2|33554432\n"; got != want {
		t.Errorf("Docker DNS inspect template=%q, want %q", got, want)
	}
	var logTemplate bytes.Buffer
	if err := writeInspectFormat(&logTemplate, []InspectInfo{info}, `{{.HostConfig.LogConfig.Type}}|{{index .HostConfig.LogConfig.Config "max-size"}}|{{index .HostConfig.LogConfig.Config "max-file"}}`); err != nil {
		t.Fatalf("Docker log-config inspect template: %v", err)
	}
	if got, want := logTemplate.String(), "json-file|65536|3\n"; got != want {
		t.Errorf("Docker log-config inspect template=%q, want %q", got, want)
	}
	// As Docker's, a container restarts by no policy unless its run gives
	// one, which TTC's does not.
	var restartTemplate bytes.Buffer
	if err := writeInspectFormat(&restartTemplate, []InspectInfo{info}, `{{.HostConfig.RestartPolicy.Name}}|{{.HostConfig.RestartPolicy.MaximumRetryCount}}|{{json .HostConfig.RestartPolicy}}|{{.HostConfig.MemorySwap}}`); err != nil {
		t.Fatalf("Docker restart-policy inspect template: %v", err)
	}
	if got, want := restartTemplate.String(), `no|0|{"Name":"no","MaximumRetryCount":0}|`+strconv.FormatInt(info.HostConfig.MemorySwap, 10)+"\n"; got != want {
		t.Errorf("Docker restart-policy inspect template=%q, want %q", got, want)
	}

	if len(info.TTC.Branches) != 2 || info.TTC.Branches[0].Metadata.ID != "child" {
		t.Errorf("TTC branches=%+v", info.TTC.Branches)
	}
}

func TestInternalAutoRemoveNowForcesRemoval(t *testing.T) {
	b := &fakeBackend{
		waitStatus: uint32(7 << 8),
		inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{
			Metadata: Branch{ID: "main", State: "exited"},
		}}}},
	}
	if err := runAutoRemoveNow([]string{"demo@main"}, b); err != nil {
		t.Fatalf("runAutoRemoveNow: %v", err)
	}
	if b.removed != "demo" || !b.removeForce || !b.removeVolumes {
		t.Errorf("remove=(%q, force=%t, volumes=%t)", b.removed, b.removeForce, b.removeVolumes)
	}
	if err := runAutoRemoveNow([]string{"demo"}, b); err == nil {
		t.Fatal("internal auto-remove accepted an unqualified family")
	}
}

func TestInternalAutoRemovePreservesForkedPeers(t *testing.T) {
	b := &fakeBackend{
		inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
			{Metadata: Branch{ID: "main", State: "exited"}},
			{Metadata: Branch{ID: "child", State: "running"}},
		}}},
	}
	if err := runAutoRemoveNow([]string{"demo@main"}, b); err != nil {
		t.Fatalf("runAutoRemoveNow: %v", err)
	}
	if b.destroyed != (selector{container: "demo", branch: "main"}) || !b.destroyForce {
		t.Errorf("destroyed=%+v force=%t", b.destroyed, b.destroyForce)
	}
	if b.removed != "" {
		t.Errorf("removed family %q despite live peer", b.removed)
	}
}

func TestRemove(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"rm", "--force", "--volumes", "demo"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("rm status=%d, stderr=%q", status, stderr.String())
	}
	if b.removed != "demo" || !b.removeForce || !b.removeVolumes || stdout.String() != "demo\n" {
		t.Errorf("removed=%q force=%t volumes=%t output=%q", b.removed, b.removeForce, b.removeVolumes, stdout.String())
	}
}

func TestListJSON(t *testing.T) {
	b := &fakeBackend{families: []Family{{ID: "web", State: "running", Branches: []Branch{{ID: "main", State: "running"}}}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"ls", "--json"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("status=%d, stderr=%q", status, stderr.String())
	}
	want := `"id": "web"`
	if !strings.Contains(stdout.String(), want) {
		t.Errorf("JSON output %q does not contain %q", stdout.String(), want)
	}
}

func TestKillParsesSignalAndSelectsBranch(t *testing.T) {
	b := &fakeBackend{}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"kill", "--signal", "SIGTERM", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("kill status=%d, stderr=%q", status, stderr.String())
	}
	if len(b.signals) != 1 || b.signals[0].target != (selector{container: "web", branch: "child"}) || b.signals[0].signal != 15 || b.signals[0].all {
		t.Errorf("signal calls=%+v", b.signals)
	}
	b = &fakeBackend{}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"kill", "web@child", "SIGUSR1"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("positional kill status=%d, stderr=%q", status, stderr.String())
	}
	if len(b.signals) != 1 || b.signals[0].target != (selector{container: "web", branch: "child"}) || b.signals[0].signal != 10 {
		t.Errorf("positional signal calls=%+v", b.signals)
	}
}

// A kill of a branch with no runtime, created, exited, failed or dehydrated,
// says so, as Docker's says that a container is not running, without asking
// runsc, which found no file for it.
func TestKillOfABranchWithoutARuntime(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", State: "stopped", CreatedAt: time.Unix(1, 0).UTC()},
			{ID: "cold", State: "dehydrated", CreatedAt: time.Unix(2, 0).UTC()},
			{ID: "live", State: "running", CreatedAt: time.Unix(3, 0).UTC()},
			{ID: "made", State: "created", CreatedAt: time.Unix(4, 0).UTC()},
			{ID: "lost", State: "failed", CreatedAt: time.Unix(5, 0).UTC()},
			{ID: "gone", State: "dead", CreatedAt: time.Unix(6, 0).UTC()},
		},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	for branch, state := range map[string]string{"main": "exited", "cold": "dehydrated", "made": "created", "lost": "failed", "gone": "dead"} {
		want := "branch is not running (" + state + ")"
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{"kill", "web@" + branch}, &stdout, &stderr, backend); status != 1 || !strings.Contains(stderr.String(), "signaling web@"+branch+": "+want) {
			t.Errorf("kill of %s: status=%d, stderr=%q, want %q", branch, status, stderr.String(), want)
		}
	}
	// Nor are its processes listed, as Docker's top says.
	for branch, state := range map[string]string{"main": "exited", "cold": "dehydrated", "made": "created", "lost": "failed", "gone": "dead"} {
		want := "branch is not running (" + state + ")"
		var stdout, stderr bytes.Buffer
		if status := runCommand([]string{"top", "web@" + branch}, &stdout, &stderr, backend); status != 1 || !strings.Contains(stderr.String(), "listing processes in web@"+branch+": "+want) {
			t.Errorf("top of %s: status=%d, stderr=%q, want %q", branch, status, stderr.String(), want)
		}
	}
	if data, _ := os.ReadFile(calls); len(data) != 0 {
		t.Errorf("runsc was asked to signal or list a branch without a runtime: %q", data)
	}
	if err := backend.signal(selector{container: "web", branch: "live"}, 9, false); err != nil {
		t.Fatalf("signal of a running branch: %v", err)
	}
	if data, err := os.ReadFile(calls); err != nil || !strings.Contains(string(data), "timetravel --signal 9 web signal live") {
		t.Errorf("runsc calls=(%q, %v), want the running branch signaled", data, err)
	}
	// The runsc here lists nothing, which is no list to decode, but it is
	// asked for the running branch's.
	if _, err := backend.processes(selector{container: "web", branch: "live"}); err == nil || strings.Contains(err.Error(), "not running") {
		t.Errorf("processes of a running branch: %v, want runsc's list decoded", err)
	}
	if data, err := os.ReadFile(calls); err != nil || !strings.Contains(string(data), "timetravel web ps live") {
		t.Errorf("runsc calls=(%q, %v), want the running branch's processes listed", data, err)
	}
}

func TestStopGraceful(t *testing.T) {
	timeout := 3
	b := &fakeBackend{inspectInfo: InspectInfo{
		Config:     InspectConfig{StopSignal: "SIGUSR1"},
		HostConfig: InspectHostConfig{StopTimeout: &timeout},
		TTC:        TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "child", State: "running"}}}},
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"stop", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("stop status=%d, stderr=%q", status, stderr.String())
	}
	if len(b.signals) != 1 || b.signals[0].signal != 10 {
		t.Errorf("signal calls=%+v, want configured SIGUSR1 only", b.signals)
	}
	if b.waited != (selector{container: "web", branch: "child"}) {
		t.Errorf("wait target=%+v", b.waited)
	}
	want := selector{container: "web", branch: "child"}
	if b.preparedStop != want || b.discarded != want {
		t.Errorf("prepare=%+v discard=%+v, want %+v", b.preparedStop, b.discarded, want)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	timeout := 0
	b := &fakeBackend{
		waitRelease: make(chan struct{}),
		inspectInfo: InspectInfo{
			Config:     InspectConfig{StopSignal: "SIGUSR2"},
			HostConfig: InspectHostConfig{StopTimeout: &timeout},
			TTC:        TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "main", State: "running"}}}},
		},
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"stop", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("stop status=%d, stderr=%q", status, stderr.String())
	}
	if len(b.signals) != 2 || b.signals[0].signal != 12 || b.signals[1].signal != 9 {
		t.Errorf("signal calls=%+v, want configured SIGUSR2 then SIGKILL", b.signals)
	}
}

func TestStopAcceptsGracefulExitRacingWithKill(t *testing.T) {
	timeout := 0
	b := &fakeBackend{
		waitRelease: make(chan struct{}),
		killErr:     errors.New("control socket closed"),
		inspectInfo: InspectInfo{
			Config:     InspectConfig{StopSignal: "SIGTERM"},
			HostConfig: InspectHostConfig{StopTimeout: &timeout},
			TTC:        TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "main", State: "running"}}}},
		},
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"stop", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("stop race status=%d, stderr=%q", status, stderr.String())
	}
}

func TestStopTimeoutOverride(t *testing.T) {
	configuredTimeout := 30
	b := &fakeBackend{
		waitRelease: make(chan struct{}),
		inspectInfo: InspectInfo{
			Config:     InspectConfig{StopSignal: "SIGTERM"},
			HostConfig: InspectHostConfig{StopTimeout: &configuredTimeout},
			TTC:        TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "main", State: "running"}}}},
		},
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"stop", "--time", "0", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("stop override status=%d, stderr=%q", status, stderr.String())
	}
	if len(b.signals) != 2 || b.signals[0].signal != 15 || b.signals[1].signal != 9 {
		t.Errorf("signal calls=%+v, want SIGTERM then immediate SIGKILL", b.signals)
	}
}

func TestStopAndRestartSignalOverride(t *testing.T) {
	timeout := 3
	newBackend := func() *fakeBackend {
		return &fakeBackend{inspectInfo: InspectInfo{
			Config:     InspectConfig{StopSignal: "SIGQUIT"},
			HostConfig: InspectHostConfig{StopTimeout: &timeout},
			TTC:        TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "main", State: "running"}}}},
		}}
	}
	// -s/--signal sends its signal in place of the container's stop
	// signal, as Docker's stop and restart do.
	for _, test := range []struct {
		args []string
		want int
	}{
		{[]string{"stop", "-s", "USR1", "web@main"}, 10},
		{[]string{"stop", "--signal=SIGHUP", "web"}, 1},
		{[]string{"stop", "--signal", "2", "-t", "1", "web@main"}, 2},
		{[]string{"stop", "--signal", "", "web@main"}, 3},
		{[]string{"restart", "--signal", "USR2", "web"}, 12},
		{[]string{"restart", "-s", "HUP", "-t", "1", "web@main"}, 1},
	} {
		b := newBackend()
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%q: status=%d, stderr=%q", test.args, status, stderr.String())
		}
		if len(b.signals) != 1 || b.signals[0].signal != test.want || b.signals[0].target != (selector{container: "web", branch: "main"}) {
			t.Errorf("%q: signal calls=%+v, want %d only", test.args, b.signals, test.want)
		}
	}
	for _, args := range [][]string{{"stop", "-s", "NOSUCH", "web@main"}, {"restart", "--signal", "0", "web@main"}} {
		b := newBackend()
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status == 0 || !strings.Contains(stderr.String(), "unknown signal") || len(b.signals) != 0 {
			t.Errorf("%q: status=%d, stderr=%q, signals=%+v", args, status, stderr.String(), b.signals)
		}
	}
}

func TestWaitPrintsDockerExitCodesInArgumentOrder(t *testing.T) {
	main := selector{container: "web", branch: "main"}
	child := selector{container: "web", branch: "child"}
	b := &fakeBackend{waitStatuses: map[selector]uint32{
		main:  uint32(7 << 8),
		child: uint32(syscall.SIGTERM),
	}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"container", "wait", "web@main", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("wait status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "7\n143\n"; got != want {
		t.Errorf("wait output=%q, want %q", got, want)
	}
	b.mu.Lock()
	calls := append([]selector(nil), b.waitCalls...)
	b.mu.Unlock()
	if len(calls) != 2 || !containsSelector(calls, main) || !containsSelector(calls, child) {
		t.Errorf("wait calls=%+v", calls)
	}

	b = &fakeBackend{}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"wait", "--condition", "removed", "web"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("wait accepted unsupported removed condition")
	}
}

func TestWaitDurableAcceptsAuthoritativeStandaloneLocalState(t *testing.T) {
	b := &authoritativeWaitBackend{
		fakeBackend: &fakeBackend{
			localDurable: true,
			inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{
				Metadata: Branch{ID: "child", State: "dehydrated", StorageState: "local"},
			}}}},
		},
		// runtimeBackend has this method even in standalone mode. Its false
		// result means that the authority is inapplicable, not that local durability can
		// never converge.
		durable: false,
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"wait", "--condition", "durable", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("wait durable status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "web@child\n"; got != want {
		t.Fatalf("wait durable output=%q, want %q", got, want)
	}
}

// A live branch has no durable state, so waiting for it fails at once rather
// than never returning.
func TestWaitDurableRefusesALiveBranch(t *testing.T) {
	for _, state := range []string{"running", "paused"} {
		b := &fakeBackend{
			localDurable: true,
			inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{
				Metadata: Branch{ID: "child", State: state, StorageState: "local"},
			}}}},
		}
		var stdout, stderr bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- runCommand([]string{"wait", "--condition", "durable", "web@child"}, &stdout, &stderr, b)
		}()
		select {
		case status := <-done:
			if status == 0 || !strings.Contains(stderr.String(), "only a stopped or dehydrated branch") {
				t.Fatalf("%s: wait durable status=%d stderr=%q, want a refusal", state, status, stderr.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: wait durable on a live branch did not return", state)
		}
	}
}

// A family target pauses its running branches and resumes its paused ones,
// as the help for pause and resume says.
func TestPauseAndResumeAFamily(t *testing.T) {
	b := &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
		{Metadata: Branch{ID: "main", State: "running"}},
		{Metadata: Branch{ID: "held", State: "paused"}},
		{Metadata: Branch{ID: "done", State: "exited"}},
		{Metadata: Branch{ID: "work", State: "running"}},
	}}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"pause", "web"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("pause web status=%d stderr=%q", status, stderr.String())
	}
	if want := []selector{{container: "web", branch: "main"}, {container: "web", branch: "work"}}; !reflect.DeepEqual(b.pausedAll, want) {
		t.Fatalf("paused %+v, want the running branches %+v", b.pausedAll, want)
	}
	if status := runCommand([]string{"resume", "web"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("resume web status=%d stderr=%q", status, stderr.String())
	}
	if want := []selector{{container: "web", branch: "held"}}; !reflect.DeepEqual(b.resumedAll, want) {
		t.Fatalf("resumed %+v, want the paused branch %+v", b.resumedAll, want)
	}
}

type authoritativeWaitBackend struct {
	*fakeBackend
	durable bool
}

func (b *authoritativeWaitBackend) authoritativeBranchDurable(selector) (bool, error) {
	return b.durable, nil
}

func TestWaitDurableUsesClusterAuthorityInsteadOfStaleLocalMetadata(t *testing.T) {
	b := &authoritativeWaitBackend{
		fakeBackend: &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{
			Metadata: Branch{ID: "child", State: "dehydrating", StorageState: "local"},
		}}}}},
		durable: true,
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"wait", "--condition", "durable", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("wait durable status=%d, stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "web@child\n"; got != want {
		t.Fatalf("wait durable output=%q, want %q", got, want)
	}
}

// A fork of a dehydrated branch away from the node that holds its capture
// waits for the branch's publication to write its image to the shared store,
// as a remote fork's target reads it from there, and says it waited.
func TestForkOfAPublishingBranchWaitsForItsImage(t *testing.T) {
	root := t.TempDir()
	bundleDir := filepath.Join(root, "containers", "web", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := ttcbundle.BranchInfo{ID: "main", State: "dehydrated", StorageState: "publishing", PublicationID: "publication-2", CreatedAt: time.Now()}
	info := ttcbundle.ContainerInfo{ID: "web", Name: "web", BundleDir: bundleDir, Branches: []ttcbundle.BranchInfo{branch}}
	if err := writeCurrentBundleFixture(filepath.Join(root, "containers", "web", "container.json"), info); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{dataRoot: root, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{authority: &cluster.AuthorityCatalog{}}}
	target := selector{container: "web", branch: "main"}
	store := ttcbundle.Store{Root: root}
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = store.CompleteBranchPublication("web", "main", "publication-2", filepath.Join(root, "manifest.json"), "", false)
	}()
	started := time.Now()
	waited, err := b.awaitSharedDehydratedSource(info, target, target, branch)
	if err != nil || !waited {
		t.Fatalf("awaitSharedDehydratedSource = %t, %v; want it to wait for the image", waited, err)
	}
	if elapsed := time.Since(started); elapsed < 150*time.Millisecond {
		t.Fatalf("awaitSharedDehydratedSource returned after %v, before the image was shared", elapsed)
	}
	// Shared, the image is forked at once.
	shared, err := store.LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	record, err := persistentBranchInfo(shared, "main")
	if err != nil {
		t.Fatal(err)
	}
	if waited, err := b.awaitSharedDehydratedSource(shared, target, target, record); err != nil || waited {
		t.Fatalf("awaitSharedDehydratedSource of a shared image = %t, %v; want no wait", waited, err)
	}
}

// movedStopBackend's branch was rehydrated on another node while a stop
// waited for its dehydration.
type movedStopBackend struct {
	*fakeBackend
	moved []selector
}

func (b *movedStopBackend) authoritativeBranchDurable(target selector) (bool, error) {
	return false, fmt.Errorf("%s is running: only a stopped or dehydrated branch has durable state to wait for", target)
}

func (b *movedStopBackend) branchMovedAway(target selector) bool {
	b.moved = append(b.moved, target)
	return true
}

// A stop of a dehydrating branch that another node rehydrates meanwhile has
// done nothing, and asks whether the branch has moved, for its daemon to send
// the stop where it went.
func TestStopOfABranchRehydratedElsewhereAsksWhereItWent(t *testing.T) {
	b := &movedStopBackend{fakeBackend: &fakeBackend{}}
	target := branchOperationTarget{selector: selector{container: "web", branch: "child"}, state: "dehydrating"}
	if err := stopBranchLifecycle(target, 15, 10, b, true); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("stopBranchLifecycle = %v, want the wait's failure", err)
	}
	if len(b.moved) != 1 || b.moved[0] != target.selector {
		t.Fatalf("asked whether %v moved, want %v", b.moved, target.selector)
	}
}

// A stop of a dehydrating branch waits for the branch's publication for so
// long, then gives up rather than hold the command for as long as the
// publication retries.
func TestWaitForDurableBranchUntilGivesUpAtItsDeadline(t *testing.T) {
	b := &authoritativeWaitBackend{fakeBackend: &fakeBackend{}}
	target := selector{container: "web", branch: "child"}
	started := time.Now()
	result := waitForDurableBranchUntil(target, b, started.Add(200*time.Millisecond))
	if result.err == nil || !strings.Contains(result.err.Error(), "still under way") {
		t.Fatalf("waitForDurableBranchUntil = %v, want the publication still under way", result.err)
	}
	if elapsed := time.Since(started); elapsed < 200*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("waitForDurableBranchUntil gave up after %v, want its deadline", elapsed)
	}
	b.durable = true
	if result := waitForDurableBranchUntil(target, b, time.Now().Add(time.Minute)); result.err != nil {
		t.Fatalf("waitForDurableBranchUntil of a durable branch = %v", result.err)
	}
}

func containsSelector(values []selector, target selector) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func TestStopPausedAndDehydratedDiscardsWithoutResume(t *testing.T) {
	for _, state := range []string{"paused", "dehydrated"} {
		t.Run(state, func(t *testing.T) {
			b := &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "child", State: state}}}}}}
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{"stop", "web@child"}, &stdout, &stderr, b); status != 0 {
				t.Fatalf("stop status=%d stderr=%q", status, stderr.String())
			}
			if len(b.signals) != 0 || b.resumed.container != "" || b.preparedStop.container != "" {
				t.Fatalf("stop %s signaled/resumed/prepared: signals=%+v resumed=%+v prepared=%+v", state, b.signals, b.resumed, b.preparedStop)
			}
			if b.discarded != (selector{container: "web", branch: "child"}) {
				t.Fatalf("discarded=%+v", b.discarded)
			}
			wantPrepared := 0
			if state == "paused" {
				wantPrepared = 1
			}
			if got := len(b.preparedPausedStops); got != wantPrepared {
				t.Fatalf("paused filesystem preparations=%+v, want %d", b.preparedPausedStops, wantPrepared)
			}
		})
	}
}

func TestStopDehydratingWaitsForSealedFilesystemPublication(t *testing.T) {
	fake := &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
		{Metadata: Branch{ID: "child", State: "dehydrating", StorageState: "publishing"}},
	}}}}
	b := &authoritativeWaitBackend{
		fakeBackend: fake,
		durable:     true,
	}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"stop", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("stop status=%d stderr=%q", status, stderr.String())
	}
	if b.discarded != (selector{container: "web", branch: "child"}) {
		t.Fatalf("discarded=%+v", b.discarded)
	}
}

func TestStopFamilyAppliesBranchStateSemantics(t *testing.T) {
	b := &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
		{Metadata: Branch{ID: "main", State: "running"}},
		{Metadata: Branch{ID: "paused", State: "paused"}},
		{Metadata: Branch{ID: "cold", State: "dehydrated"}},
		{Metadata: Branch{ID: "done", State: "exited"}},
	}}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"stop", "web"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("stop family status=%d stderr=%q", status, stderr.String())
	}
	if got, want := stdout.String(), "web\n"; got != want {
		t.Fatalf("stdout=%q, want %q", got, want)
	}
	if len(b.signals) != 1 || b.signals[0].target != (selector{container: "web", branch: "main"}) {
		t.Fatalf("family stop signals=%+v", b.signals)
	}
	wantDiscards := []selector{{container: "web", branch: "cold"}, {container: "web", branch: "done"}, {container: "web", branch: "main"}, {container: "web", branch: "paused"}}
	if !reflect.DeepEqual(b.discards, wantDiscards) {
		t.Fatalf("family stop discards=%+v, want %+v", b.discards, wantDiscards)
	}
	if b.resumed.container != "" {
		t.Fatalf("family stop resumed %+v", b.resumed)
	}
}

func TestDehydrateAcceptsBranchOrFamily(t *testing.T) {
	b := &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
		{Metadata: Branch{ID: "main", State: "running"}},
		{Metadata: Branch{ID: "paused", State: "paused"}},
		{Metadata: Branch{ID: "cold", State: "dehydrated"}},
	}}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"dehydrate", "web"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("dehydrate family status=%d stderr=%q", status, stderr.String())
	}
	want := []selector{{container: "web", branch: "main"}, {container: "web", branch: "paused"}}
	if !reflect.DeepEqual(b.dehydratedTargets, want) {
		t.Fatalf("dehydrated=%+v, want %+v", b.dehydratedTargets, want)
	}
	b.dehydratedTargets = nil
	if status := runCommand([]string{"dehydrate", "web@paused"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("dehydrate branch status=%d stderr=%q", status, stderr.String())
	}
	if !reflect.DeepEqual(b.dehydratedTargets, []selector{{container: "web", branch: "paused"}}) {
		t.Fatalf("branch dehydration=%+v", b.dehydratedTargets)
	}
}

func TestRestartRunningExitedPausedAndDehydratedBranches(t *testing.T) {
	for _, test := range []struct {
		name        string
		state       string
		wantSignal  bool
		wantDiscard bool
	}{
		{name: "running", state: "running", wantSignal: true, wantDiscard: true},
		{name: "exited", state: "exited"},
		{name: "paused", state: "paused", wantDiscard: true},
		{name: "dehydrated", state: "dehydrated", wantDiscard: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			timeout := 1
			b := &fakeBackend{inspectInfo: InspectInfo{
				Config:     InspectConfig{StopSignal: "SIGQUIT"},
				HostConfig: InspectHostConfig{StopTimeout: &timeout},
				TTC:        TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "child", State: test.state}}}},
			}}
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{"restart", "web@child"}, &stdout, &stderr, b); status != 0 {
				t.Fatalf("restart status=%d, stderr=%q", status, stderr.String())
			}
			if got, want := stdout.String(), "web@child\n"; got != want {
				t.Errorf("restart output=%q, want %q", got, want)
			}
			wantTarget := selector{container: "web", branch: "child"}
			if got, want := b.startCalls, []startCall{{target: wantTarget, detach: true}}; !reflect.DeepEqual(got, want) {
				t.Errorf("start calls=%+v, want %+v", got, want)
			}
			if got := len(b.signals) != 0; got != test.wantSignal {
				t.Errorf("signals=%+v, wantSignal=%t", b.signals, test.wantSignal)
			}
			if test.wantSignal && (len(b.signals) != 1 || b.signals[0].target != wantTarget || b.signals[0].signal != 3) {
				t.Errorf("restart signals=%+v, want configured child SIGQUIT", b.signals)
			}
			if test.wantDiscard != (b.discarded == wantTarget) {
				t.Errorf("discarded=%+v, wantDiscard=%t", b.discarded, test.wantDiscard)
			}
			if b.resumed.container != "" {
				t.Errorf("restart resumed branch: %+v", b.resumed)
			}
		})
	}

	peerInfo := InspectInfo{
		TTC: TTCInspectInfo{Branches: []InspectBranch{
			{Metadata: Branch{ID: "main", State: "exited"}},
			{Metadata: Branch{ID: "child", State: "running"}},
		}},
	}
	b := &fakeBackend{inspectInfo: peerInfo}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"restart", "web@main"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("restart with active peer status=%d stderr=%q", status, stderr.String())
	}
	if got, want := b.startCalls, []startCall{{target: selector{container: "web", branch: "main"}, detach: true}}; !reflect.DeepEqual(got, want) {
		t.Errorf("restart starts=%+v, want %+v", got, want)
	}

	b = &fakeBackend{inspectInfo: InspectInfo{
		TTC: TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: defaultBranchID, State: "exited"}}}},
	}}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"restart", "--force", "web"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("restart main container status=%d stderr=%q", status, stderr.String())
	}
	if got, want := b.startCalls, []startCall{{target: selector{container: "web", branch: defaultBranchID}, detach: true}}; !reflect.DeepEqual(got, want) {
		t.Errorf("main-container restart starts=%+v, want %+v", got, want)
	}
	if got, want := stdout.String(), "web\n"; got != want {
		t.Errorf("main-container restart output=%q, want %q", got, want)
	}
}

// explicitStopBackend records the order of a paused branch's stop: the fence
// on its console follower's exit report, the filesystem's preparation, the
// discard that ends the init, and how the fence was finished.
type explicitStopBackend struct {
	*fakeBackend
	events     []string
	prepareErr error
}

func (b *explicitStopBackend) beginExplicitInitStop(target selector) (func(bool), error) {
	b.events = append(b.events, "fence "+target.String())
	return func(commit bool) {
		b.events = append(b.events, fmt.Sprintf("finish %t", commit))
	}, nil
}

func (b *explicitStopBackend) preparePausedStop(target selector) error {
	b.events = append(b.events, "prepare")
	if b.prepareErr != nil {
		return b.prepareErr
	}
	return b.fakeBackend.preparePausedStop(target)
}

func (b *explicitStopBackend) discard(target selector) error {
	b.events = append(b.events, "discard")
	return b.fakeBackend.discard(target)
}

func (b *explicitStopBackend) start(target selector, detach, interactive bool) (int, error) {
	b.events = append(b.events, "start")
	return b.fakeBackend.start(target, detach, interactive)
}

// A restart's fresh start of a paused branch must not be discarded by the
// late report of the old init's end, which the stop owns: it fences the
// report before it discards the init.
func TestStopPausedFencesConsoleExitReport(t *testing.T) {
	paused := InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{Metadata: Branch{ID: "child", State: "paused"}}}}}
	b := &explicitStopBackend{fakeBackend: &fakeBackend{inspectInfo: paused}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"restart", "web@child"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("restart status=%d stderr=%q", status, stderr.String())
	}
	if want := []string{"fence web@child", "prepare", "discard", "finish true", "start"}; !reflect.DeepEqual(b.events, want) {
		t.Errorf("restart of a paused branch=%q, want %q", b.events, want)
	}

	// A stop that fails before it ends the init gives the fence up.
	b = &explicitStopBackend{fakeBackend: &fakeBackend{inspectInfo: paused}, prepareErr: errors.New("sealing failed")}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"stop", "web@child"}, &stdout, &stderr, b); status == 0 {
		t.Fatal("stop succeeded although preparing the paused branch failed")
	}
	if want := []string{"fence web@child", "prepare", "finish false"}; !reflect.DeepEqual(b.events, want) {
		t.Errorf("failed stop of a paused branch=%q, want %q", b.events, want)
	}
}

func TestFreshStartPeers(t *testing.T) {
	info := ttcbundle.ContainerInfo{Branches: []ttcbundle.BranchInfo{
		{ID: "target", State: "exited"},
		{ID: "z-running", State: "running"},
		{ID: "a-paused", State: "paused"},
		{ID: "cold", State: "dehydrated"},
		{ID: "old", State: "stopped"},
		// A corrupted branch, which only rm is left to, refused every
		// start of its runtime's other branches.
		{ID: "lost", State: "corrupted"},
	}}
	got, err := freshStartPeers(info, selector{container: "demo", branch: "target"}, "")
	if err != nil {
		t.Fatalf("freshStartPeers: %v", err)
	}
	want := []selector{
		{container: "demo", branch: "a-paused"},
		{container: "demo", branch: "z-running"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("freshStartPeers=%+v, want %+v", got, want)
	}

	// A branch still dehydrating once the start holds the lifecycle lock is
	// one whose publication is under way, which needs no runtime.
	info.Branches = append(info.Branches, ttcbundle.BranchInfo{ID: "publishing", State: "dehydrating"})
	got, err = freshStartPeers(info, selector{container: "demo", branch: "target"}, "")
	if err != nil {
		t.Fatalf("freshStartPeers beside a publication: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("freshStartPeers beside a publication=%+v, want %+v", got, want)
	}
	info.Branches = append(info.Branches, ttcbundle.BranchInfo{ID: "busy", State: "rehydrating"})
	if _, err := freshStartPeers(info, selector{container: "demo", branch: "target"}, ""); err == nil || !strings.Contains(err.Error(), "busy is rehydrating") {
		t.Fatalf("freshStartPeers transient error=%v", err)
	}

	info.Branches = []ttcbundle.BranchInfo{
		{ID: "target", NodeID: "node-a", State: "exited"},
		{ID: "local", NodeID: "node-a", State: "running"},
		{ID: "remote", NodeID: "node-b", State: "running"},
		{ID: "unplaced", State: "dehydrating"},
	}
	got, err = freshStartPeers(info, selector{container: "demo", branch: "target"}, "node-a")
	if err != nil {
		t.Fatalf("freshStartPeers distributed: %v", err)
	}
	want = []selector{{container: "demo", branch: "local"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("distributed freshStartPeers=%+v, want %+v", got, want)
	}
}

func TestRehydrateAcceptsPublishingCapture(t *testing.T) {
	target := selector{container: "web", branch: "main"}
	b := &fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{{
		Metadata: Branch{ID: target.branch, State: "dehydrating"},
	}}}}}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"rehydrate", target.String()}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("rehydrate publishing capture status=%d stderr=%q", status, stderr.String())
	}
	if got := b.rehydratedTargets; !reflect.DeepEqual(got, []selector{target}) {
		t.Fatalf("rehydrated targets=%+v, want %+v", got, []selector{target})
	}
}

func TestAcquireConsoleStdinIsExclusiveAndReleasable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.stdin.lock")
	target := selector{container: "demo", branch: "main"}
	first, err := acquireConsoleStdin(path, target)
	if err != nil {
		t.Fatalf("first acquireConsoleStdin: %v", err)
	}
	if _, err := acquireConsoleStdin(path, target); err == nil {
		first.Close()
		t.Fatal("second acquireConsoleStdin succeeded")
	} else if !strings.Contains(err.Error(), "stdin for demo@main is already attached") {
		first.Close()
		t.Fatalf("second acquireConsoleStdin error=%q", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("closing first owner: %v", err)
	}
	second, err := acquireConsoleStdin(path, target)
	if err != nil {
		t.Fatalf("reacquireConsoleStdin: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("closing second owner: %v", err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("stating stdin lock: %v", err)
	} else if info.Mode().Perm() != 0600 {
		t.Errorf("stdin lock mode=%o, want 600", info.Mode().Perm())
	}
}

func TestParseSignal(t *testing.T) {
	for _, test := range []struct {
		value string
		want  int
	}{
		{value: "9", want: 9},
		{value: "KILL", want: 9},
		{value: "sigusr1", want: 10},
	} {
		got, err := parseSignal(test.value)
		if err != nil || got != test.want {
			t.Errorf("parseSignal(%q)=(%d, %v), want (%d, nil)", test.value, got, err, test.want)
		}
	}
	if _, err := parseSignal("NOPE"); err == nil {
		t.Error("parseSignal(NOPE) succeeded")
	}
}

func TestReadConsoleWaitStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.wait-status")
	if status, found, err := readConsoleWaitStatus(path); err != nil || found || status != 0 {
		t.Fatalf("missing status=(%d, %t, %v), want (0, false, nil)", status, found, err)
	}
	if err := os.WriteFile(path, []byte("1792\n"), 0600); err != nil {
		t.Fatalf("writing status: %v", err)
	}
	if status, found, err := readConsoleWaitStatus(path); err != nil || !found || status != 1792 {
		t.Fatalf("status=(%d, %t, %v), want (1792, true, nil)", status, found, err)
	}
	if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
		t.Fatalf("writing invalid status: %v", err)
	}
	if _, _, err := readConsoleWaitStatus(path); err == nil {
		t.Fatal("invalid status was accepted")
	}
}

// TestRecordDiscardedWaitStatus checks that a discard keeps a whole wait
// status recorded, and replaces with SIGKILL's one missing or not whole: an
// empty status, which a write in place on a full disk left, failed every start
// of a cluster's daemon after. A status that cannot be read is left as it is.
func TestRecordDiscardedWaitStatus(t *testing.T) {
	killed := uint32(linux.WaitStatusTerminationSignal(linux.SIGKILL))
	for _, test := range []struct {
		name, content string
		write         bool
		want          uint32
	}{
		{name: "missing", want: killed},
		{name: "empty", write: true, want: killed},
		{name: "not a status", content: "partial", write: true, want: killed},
		{name: "whole", content: "1792\n", write: true, want: 1792},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "main.wait-status")
			if test.write {
				if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := recordDiscardedWaitStatus(path); err != nil {
				t.Fatalf("recordDiscardedWaitStatus: %v", err)
			}
			if status, found, err := readConsoleWaitStatus(path); err != nil || !found || status != test.want {
				t.Fatalf("status=(%d, %t, %v), want (%d, true, nil)", status, found, err, test.want)
			}
		})
	}
	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a file of mode 0")
		}
		path := filepath.Join(t.TempDir(), "main.wait-status")
		if err := os.WriteFile(path, []byte("1792\n"), 0); err != nil {
			t.Fatal(err)
		}
		if err := recordDiscardedWaitStatus(path); err == nil {
			t.Fatal("a status that could not be read was taken for none")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if status, found, err := readConsoleWaitStatus(path); err != nil || !found || status != 1792 {
			t.Fatalf("status=(%d, %t, %v), want (1792, true, nil)", status, found, err)
		}
	})
}

// observedInitExitFixture is a standalone family, demo, whose running branch's
// init exited with status 7, as its console follower recorded, while nothing
// has yet finalized the exit.
func observedInitExitFixture(t *testing.T) (*runtimeBackend, ttcbundle.Store) {
	t.Helper()
	dataRoot := t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	containerDir := filepath.Join(dataRoot, "containers", "demo")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "demo", Name: "demo", BundleDir: bundleDir, State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, State: "running", StorageState: "local"}},
	}); err != nil {
		t.Fatal(err)
	}
	store := ttcbundle.Store{Root: dataRoot}
	paths, err := store.BranchConsolePaths("demo", defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.WaitStatus), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.WaitStatus, []byte(strconv.FormatUint(uint64(7<<8), 10)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return &runtimeBackend{root: filepath.Join(dataRoot, "runsc-root"), runsc: runsc, dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}, store
}

func TestFinalizeObservedInitExit(t *testing.T) {
	b, store := observedInitExitFixture(t)
	changed, err := b.finalizeObservedInitExit(selector{container: "demo", branch: defaultBranchID})
	if err != nil {
		t.Fatalf("finalizeObservedInitExit: %v", err)
	}
	if !changed {
		t.Fatal("completed init exit was not finalized")
	}
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := persistentBranchInfo(info, defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if branch.State != "exited" || info.ExitStatus == nil || *info.ExitStatus != 7 {
		t.Fatalf("finalized metadata=%+v branch=%+v", info, branch)
	}
}

// TestFinalizeObservedInitExitOfAnEarlierInit checks that a wait status that
// the console follower of an earlier init of a branch left, which its stop had
// already finalized, is not taken for the exit of the init that a start ran
// since, which the runtime runs: finalized, it marked the running branch
// exited, and discarded it.
func TestFinalizeObservedInitExitOfAnEarlierInit(t *testing.T) {
	b, store := observedInitExitFixture(t)
	script := `#!/bin/sh
[ "$3" = list ] && { printf '[{"id":"demo","pid":%s,"status":"running"}]\n' "$PPID"; exit 0; }
[ "$3" = timetravel ] && [ "$4" = demo ] && [ "$5" = branches ] && { echo '[{"ID":"main","State":"running"}]'; exit 0; }
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(b.runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	changed, err := b.finalizeObservedInitExit(selector{container: "demo", branch: defaultBranchID})
	if err != nil {
		t.Fatalf("finalizeObservedInitExit: %v", err)
	}
	if changed {
		t.Error("an earlier init's exit was finalized")
	}
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := persistentBranchInfo(info, defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if branch.State != "running" || branch.ExitStatus != nil {
		t.Fatalf("a running branch became %q with status %v", branch.State, branch.ExitStatus)
	}
}

// TestFinalizeObservedInitExitOfAnEmptyStatus checks that an empty wait
// status, which a write in place that a full disk cut short left, is no exit:
// refused, it failed every start of a cluster's daemon after.
func TestFinalizeObservedInitExitOfAnEmptyStatus(t *testing.T) {
	b, store := observedInitExitFixture(t)
	paths, err := store.BranchConsolePaths("demo", defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.WaitStatus, nil, 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := b.finalizeObservedInitExit(selector{container: "demo", branch: defaultBranchID})
	if err != nil {
		t.Fatalf("finalizeObservedInitExit: %v", err)
	}
	if changed {
		t.Error("an empty status was finalized as an exit")
	}
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := persistentBranchInfo(info, defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if branch.State != "running" || branch.ExitStatus != nil {
		t.Fatalf("a running branch became %q with status %v", branch.State, branch.ExitStatus)
	}
}

// capturedPublisher keeps every intent pending once it is captured: its
// capture is available, and its publication never completes.
type capturedPublisher struct{}

func (capturedPublisher) CaptureAvailable(ttcstorage.Intent) (bool, error) { return true, nil }
func (capturedPublisher) Publish(context.Context, ttcstorage.Intent) (ttcstorage.Result, error) {
	return ttcstorage.Result{}, errors.New("held")
}
func (capturedPublisher) Complete(ttcstorage.Intent, ttcstorage.Result) error { return nil }
func (capturedPublisher) Failed(ttcstorage.Intent, error, time.Time) error    { return nil }
func (capturedPublisher) Cleanup(ttcstorage.Intent) error                     { return nil }

// failedStartFixture is a backend with a publication queue, as a cluster
// node's, whose family demo's main branch exited with status 3 and whose
// publication, if publication is not "", is under way, as the stop's or
// exit's is. Its runsc runs nothing, and can start nothing.
func failedStartFixture(t *testing.T, publication string, edit func(*ttcbundle.ContainerInfo)) (*runtimeBackend, *ttcstorage.Queue) {
	t.Helper()
	dataRoot := t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	containerDir := filepath.Join(dataRoot, "containers", "demo")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	status := 3
	main := ttcbundle.BranchInfo{ID: defaultBranchID, State: "exited", ExitStatus: &status, StorageState: "local"}
	if publication != "" {
		main.PublicationID, main.StorageState = publication, "publishing"
	}
	info := ttcbundle.ContainerInfo{
		ID: "demo", Name: "demo", BundleDir: bundleDir, State: "exited", ExitStatus: &status,
		Branches: []ttcbundle.BranchInfo{main},
	}
	if edit != nil {
		edit(&info)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	queue, err := ttcstorage.Open(filepath.Join(t.TempDir(), "queue"), capturedPublisher{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(queue.Close)
	if publication != "" {
		if err := queue.Enqueue(ttcstorage.Intent{Container: "demo", Branch: defaultBranchID, PublicationID: publication, Kind: "stop", FilesystemBranch: "ttc-publish-exit"}); err != nil {
			t.Fatal(err)
		}
	}
	return &runtimeBackend{
		root: filepath.Join(dataRoot, "runsc-root"), runsc: runsc, dataRoot: dataRoot, operations: &familyOperations{},
		publicationQueue: queue, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}, queue
}

// stopPublications returns the IDs of the pending publications of demo's main
// that publish a stop.
func stopPublications(t *testing.T, queue *ttcstorage.Queue) []string {
	t.Helper()
	pending, err := queue.Pending()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, intent := range pending {
		if intent.Container == "demo" && intent.Branch == defaultBranchID && intent.Kind == "stop" {
			ids = append(ids, intent.PublicationID)
		}
	}
	return ids
}

// A start of a running branch leaves it running and succeeds, as docker
// start of a running container does: it was refused, "branch ... is
// running". The fixture's runsc refuses every command but list, so a start
// that launched anything would fail.
func TestStartOfARunningBranchLeavesItRunning(t *testing.T) {
	b, queue := failedStartFixture(t, "", func(info *ttcbundle.ContainerInfo) {
		info.State, info.ExitStatus = "running", nil
		info.Branches[0].State, info.Branches[0].ExitStatus = "running", nil
	})
	if status, err := b.start(selector{container: "demo", branch: defaultBranchID}, true, false); status != 0 || err != nil {
		t.Fatalf("start of a running branch = %d, %v; want 0, nil", status, err)
	}
	info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := persistentBranchInfo(info, defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if branch.State != "running" || branch.ExitStatus != nil {
		t.Errorf("after the start, the branch is %q with status %v, want running", branch.State, branch.ExitStatus)
	}
	if pending := stopPublications(t, queue); len(pending) != 0 {
		t.Errorf("the start queued publications %v, want none", pending)
	}
}

// A start refused for its branch's state names the branch as the client did,
// not by the family's ID, which it resolved to.
func TestStartRefusalNamesTheBranchAsGiven(t *testing.T) {
	for _, state := range []string{"paused", "dehydrated"} {
		b, _ := failedStartFixture(t, "", func(info *ttcbundle.ContainerInfo) {
			info.Name = "web"
			info.State, info.ExitStatus = state, nil
			info.Branches[0].State, info.Branches[0].ExitStatus = state, nil
		})
		_, err := b.start(selector{container: "web", branch: defaultBranchID}, true, false)
		if want := "branch web@main is " + state; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("start of a %s branch: %v, want %q", state, err, want)
		}
	}
}

// A pause or a resume that the runtime refuses for its branch's state, as it
// refuses a pause of a branch it has paused, is refused as the branch's record
// refuses one, naming the branch as the client did; its other failures stay
// as they are.
func TestRuntimeStateRefusalNamesTheBranchAsGiven(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
[ "$3" = list ] && { echo '[]'; exit 0; }
case "$3 $4 $5 $6" in
"timetravel fam1 pause main")
	echo 'timetravel pause failed: pausing live branch "main": branch "main" is paused, not running' >&2
	exit 1
	;;
"timetravel fam1 resume main")
	echo 'timetravel resume failed: resuming live branch "main": branch "main" is running, not paused' >&2
	exit 1
	;;
"timetravel fam1 pause other")
	echo 'timetravel pause failed: pausing live branch "other": branch "other" is the last branch in its container family' >&2
	exit 1
	;;
esac
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "fam1")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		Name: "web", BundleDir: bundleDir, State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, State: "running"}, {ID: "other", ParentID: defaultBranchID, State: "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	target := selector{container: "web", branch: defaultBranchID}
	if err := b.pause(target); err == nil || err.Error() != "cannot pause web@main: branch is paused" {
		t.Errorf("pause of a branch its runtime has paused: %v", err)
	}
	if err := b.resume(target); err == nil || err.Error() != "cannot resume web@main: branch is running" {
		t.Errorf("resume of a branch its runtime runs: %v", err)
	}
	if err := b.pause(selector{container: "web", branch: "other"}); err == nil || strings.HasPrefix(err.Error(), "cannot") || !strings.Contains(err.Error(), `branch "other" is the last branch in its container family`) {
		t.Errorf("pause that its runtime failed otherwise: %v", err)
	}
	info, err := ttcbundle.Store{Root: dataRoot}.LoadContainer("fam1")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range info.Branches {
		if branch.State != "running" {
			t.Errorf("a refused command recorded %s %s", branch.ID, branch.State)
		}
	}
}

// runtimeStateRefusal rewords the runtime's refusals of a branch for its
// state alone, of the branch as the runtime names it.
func TestRuntimeStateRefusalWordsOnlyStateRefusals(t *testing.T) {
	target := selector{container: "web", branch: "c1n2"}
	for _, test := range []struct {
		err, want string
	}{
		{`timetravel pause failed: pausing live branch "x": branch "x" is paused, not running`, "cannot pause web@c1n2: branch is paused"},
		{`branch "x" is stopped, not running: exit status 1`, "cannot pause web@c1n2: branch is exited"},
		// Not a refusal for its state, or not of the branch.
		{`timetravel pause failed: pausing live branch "x": branch "x" is destroying`, ""},
		{`timetravel pause failed: pausing live branch "x": branch "x" is the last one left, not removable`, ""},
		{`timetravel pause failed: pausing live branch "x": branch "x" is , not running`, ""},
		{`timetravel pause failed: pausing live branch "y": branch "y" is paused, not running`, ""},
		{`timetravel pause failed: loading container: file does not exist`, ""},
	} {
		want := test.want
		if want == "" {
			want = test.err
		}
		if got := runtimeStateRefusal(errors.New(test.err), "pause", target, "x"); got.Error() != want {
			t.Errorf("runtimeStateRefusal(%q) = %q, want %q", test.err, got, want)
		}
	}
}

// TestAttachedStartOfARunningBranchPrintsWhatComesAfterIt checks that start -a
// of a running branch prints what the branch's init writes from then on, as
// Docker's does, and not what it wrote before, until the init exits.
func TestAttachedStartOfARunningBranchPrintsWhatComesAfterIt(t *testing.T) {
	b, _ := failedStartFixture(t, "", func(info *ttcbundle.ContainerInfo) {
		info.State, info.ExitStatus = "running", nil
		info.Branches[0].State, info.Branches[0].ExitStatus = "running", nil
	})
	b.publicationQueue = nil
	// The attachment, once it has its place in the log, waits with runsc for
	// the init to exit: the wait leaves a mark and reports the exit.
	waited := filepath.Join(t.TempDir(), "waited")
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" wait \"*) : > " + waited + "; echo '{\"wait_status\": 1280}'; exit 0 ;; esac\n" +
		"[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"
	if err := os.WriteFile(b.runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	paths, err := b.containerStore().BranchConsolePaths("demo", defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.Log, paths.Lock} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// The branch's console drain runs.
	lock, err := os.OpenFile(paths.Lock, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	log, err := os.OpenFile(paths.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if err := ttcconsole.WriteFrame(log, ttcconsole.StreamStdout, []byte("before\n")); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	b.stdout = &stdout
	type result struct {
		status int
		err    error
	}
	done := make(chan result, 1)
	go func() {
		status, err := b.start(selector{container: "demo", branch: defaultBranchID}, false, false)
		done <- result{status, err}
	}()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(waited); err == nil {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("the start returned %d, %v before it attached", r.status, r.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the start never attached")
		}
	}
	for _, frame := range []struct {
		stream byte
		data   string
	}{
		{ttcconsole.StreamStdout, "after\n"},
		{ttcconsole.StreamStdout, ""},
		{ttcconsole.StreamStderr, ""},
	} {
		if err := ttcconsole.WriteFrame(log, frame.stream, []byte(frame.data)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case r := <-done:
		if r.status != 5 || r.err != nil {
			t.Errorf("attached start of a running branch = %d, %v; want 5, nil", r.status, r.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the attached start never returned")
	}
	if got, want := stdout.String(), "after\n"; got != want {
		t.Errorf("attached start printed %q, want %q", got, want)
	}
}

// TestFailedStartPublishesTheExit checks that a start of a branch of a cluster
// that fails publishes the branch's exit, as its stop does. A restart right
// after the branch exited cancels the publication of the exit under way, a
// restart's stop makes none, and a start of a published branch claims it for
// its node: one whose start then failed left the branch on its node, never
// durable, for good.
func TestFailedStartPublishesTheExit(t *testing.T) {
	for _, publication := range []string{"publication-exit", ""} {
		b, queue := failedStartFixture(t, publication, nil)
		if _, err := b.start(selector{container: "demo", branch: defaultBranchID}, true, false); err == nil {
			t.Fatalf("publication %q: start succeeded, want it to fail", publication)
		}
		info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, defaultBranchID)
		if err != nil {
			t.Fatal(err)
		}
		if branch.State != "exited" || branch.ExitStatus == nil || *branch.ExitStatus != 3 {
			t.Errorf("publication %q: after the failed start, the branch is %q with status %v, want exited with 3", publication, branch.State, branch.ExitStatus)
		}
		if branch.PublicationID == "" || branch.PublicationID == publication {
			t.Fatalf("publication %q: after the failed start, the branch names publication %q, want a new one", publication, branch.PublicationID)
		}
		want := []string{branch.PublicationID}
		if got := slices.DeleteFunc(stopPublications(t, queue), func(id string) bool { return id == publication }); !slices.Equal(got, want) {
			t.Errorf("publication %q: pending publications %q, want %q", publication, got, want)
		}
		// A branch whose exit is being published needs no other publication.
		if err := b.publishFailedStart(selector{container: "demo", branch: defaultBranchID}, true); err != nil {
			t.Fatal(err)
		}
		if got := slices.DeleteFunc(stopPublications(t, queue), func(id string) bool { return id == publication }); !slices.Equal(got, want) {
			t.Errorf("publication %q: published again, pending publications %q, want %q", publication, got, want)
		}
	}
	// Nor does a branch that runs, one held by another node, or one of a
	// family removed when its branch exits.
	for name, edit := range map[string]func(*ttcbundle.ContainerInfo){
		"running":      func(info *ttcbundle.ContainerInfo) { info.State, info.Branches[0].State = "running", "running" },
		"another node": func(info *ttcbundle.ContainerInfo) { info.Branches[0].NodeID = "node-b" },
		"auto-remove":  func(info *ttcbundle.ContainerInfo) { info.AutoRemove = true },
	} {
		b, queue := failedStartFixture(t, "", edit)
		b.nodeID = "node-a"
		if err := b.publishFailedStart(selector{container: "demo", branch: defaultBranchID}, true); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := stopPublications(t, queue); len(got) != 0 {
			t.Errorf("%s: published %q", name, got)
		}
	}
	// Nor one that its runtime runs, which its record has yet to say.
	b, queue := failedStartFixture(t, "", nil)
	script := `#!/bin/sh
[ "$3" = list ] && { printf '[{"id":"demo","pid":%s,"status":"running"}]\n' "$PPID"; exit 0; }
[ "$3" = timetravel ] && [ "$4" = demo ] && [ "$5" = branches ] && { echo '[{"ID":"main","State":"running"}]'; exit 0; }
exit 2
`
	if err := os.WriteFile(b.runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := b.publishFailedStart(selector{container: "demo", branch: defaultBranchID}, true); err != nil {
		t.Errorf("running in its runtime: %v", err)
	}
	if got := stopPublications(t, queue); len(got) != 0 {
		t.Errorf("running in its runtime: published %q", got)
	}
	// A published branch that the start claimed for this node, and made here,
	// is published again: nothing else releases the claim, which kept the
	// branch on the node, never durable, and refused its stop.
	claimed := func(owner string, state cluster.PlacementState, storage string) (*runtimeBackend, *ttcstorage.Queue) {
		b, queue := failedStartFixture(t, "", func(info *ttcbundle.ContainerInfo) {
			main := &info.Branches[0]
			main.PublicationID, main.StorageState, main.NodeID = "publication-old", storage, "node-a"
		})
		placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := placements.Create(cluster.PlacementRecord{
			FamilyID: "demo", BranchID: defaultBranchID, PhysicalContainer: "demo", PhysicalBranch: defaultBranchID,
			OwnerNode: owner, OwnerIncarnation: "inc", State: state,
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
		b.nodeID = "node-a"
		b.distributedSource = &distributedSourceRuntime{placements: placements, transactions: &listedTransactions{}}
		return b, queue
	}
	b, queue = claimed("node-a", cluster.PlacementMaterializing, "shared")
	if err := b.publishFailedStart(selector{container: "demo", branch: defaultBranchID}, true); err != nil {
		t.Fatalf("claimed: %v", err)
	}
	info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := persistentBranchInfo(info, defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if branch.State != "exited" || branch.ExitStatus == nil || *branch.ExitStatus != 3 {
		t.Errorf("claimed: published, the branch is %q with status %v, want exited with 3", branch.State, branch.ExitStatus)
	}
	if got, want := stopPublications(t, queue), []string{branch.PublicationID}; branch.PublicationID == "publication-old" || !slices.Equal(got, want) {
		t.Errorf("claimed: the branch names publication %q and %q are pending, want a new one pending", branch.PublicationID, got)
	}
	// But not one whose filesystem the start did not make here, nor one
	// another node claimed, one placed here running, or one whose exit is
	// being published.
	for name, test := range map[string]struct {
		owner        string
		state        cluster.PlacementState
		storage      string
		materialized bool
	}{
		"not made here":   {"node-a", cluster.PlacementMaterializing, "shared", false},
		"another node's":  {"node-b", cluster.PlacementMaterializing, "shared", true},
		"placed running":  {"node-a", cluster.PlacementRunning, "shared", true},
		"being published": {"node-a", cluster.PlacementMaterializing, "publishing", true},
	} {
		b, queue := claimed(test.owner, test.state, test.storage)
		if err := b.publishFailedStart(selector{container: "demo", branch: defaultBranchID}, test.materialized); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := stopPublications(t, queue); len(got) != 0 {
			t.Errorf("%s: published %q", name, got)
		}
	}
}

// A start of a published branch of a cluster that failed before it made the
// branch run, as one that could not unpack the branch's image there, left the
// branch claimed for its node, which then could not stop: its drain refused
// the claim, "branch ... remains transiently materializing on drained node". A
// drain releases the claim of a branch that nothing runs and that is still as
// the claim found it, process-free and published; the branch can start or
// rehydrate again on any node.
func TestDrainReleasesAClaimAFailedCommandLeft(t *testing.T) {
	claimed := func(owner string, edit func(*ttcbundle.BranchInfo)) (*runtimeBackend, *cluster.PlacementStore) {
		return claimedBranchFixture(t, owner, cluster.PlacementMaterializing, edit)
	}
	check := func(name string, b *runtimeBackend, placements *cluster.PlacementStore, release bool) {
		t.Helper()
		before := claimedBranchRecord(t, b)
		released, err := b.releaseStaleClaims()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if released != release {
			t.Errorf("%s: released %t, want %t", name, released, release)
		}
		checkClaimReleased(t, name, b, placements, before, release)
	}
	for _, test := range []struct {
		name    string
		owner   string
		edit    func(*ttcbundle.BranchInfo)
		release bool
	}{
		{"exited", "node-a", nil, true},
		{"failed", "node-a", func(branch *ttcbundle.BranchInfo) { branch.State = "failed" }, true},
		{"dehydrated", "node-a", func(branch *ttcbundle.BranchInfo) { branch.State = "dehydrated" }, true},
		// A daemon killed between the claim and its record left the record
		// unplaced.
		{"claim not recorded", "node-a", func(branch *ttcbundle.BranchInfo) { branch.NodeID, branch.Unplaced = "", true }, true},
		// An older build repaired the record of a released claim to the
		// authority's "unplaced", and a restart claimed it again.
		{"repaired unplaced", "node-a", func(branch *ttcbundle.BranchInfo) { branch.State = "unplaced" }, true},
		{"made here", "node-a", func(branch *ttcbundle.BranchInfo) { branch.StorageState = "local" }, false},
		{"recorded running", "node-a", func(branch *ttcbundle.BranchInfo) { branch.State = "running" }, false},
		{"recorded on another node", "node-a", func(branch *ttcbundle.BranchInfo) { branch.NodeID = "node-b" }, false},
		{"claimed by another node", "node-b", func(branch *ttcbundle.BranchInfo) { branch.NodeID = "node-b" }, false},
	} {
		b, placements := claimed(test.owner, test.edit)
		check(test.name, b, placements, test.release)
	}
	// Nor that of one that its runtime runs, which its record has yet to
	// say.
	b, placements := claimed("node-a", nil)
	script := `#!/bin/sh
[ "$3" = list ] && { printf '[{"id":"demo","pid":%s,"status":"running"}]\n' "$PPID"; exit 0; }
[ "$3" = timetravel ] && [ "$4" = demo ] && [ "$5" = branches ] && { echo '[{"ID":"main","State":"running"}]'; exit 0; }
exit 2
`
	if err := os.WriteFile(b.runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	check("running in its runtime", b, placements, false)
	// Or whose runtime cannot list its branches.
	b, placements = claimed("node-a", nil)
	script = `#!/bin/sh
[ "$3" = list ] && { printf '[{"id":"demo","pid":%s,"status":"running"}]\n' "$PPID"; exit 0; }
exit 2
`
	if err := os.WriteFile(b.runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	check("in a runtime that cannot be listed", b, placements, false)
}

// claimedBranchFixture is failedStartFixture's backend, a cluster node,
// node-a, whose family demo has its main branch exited, published and
// recorded on node-a, as edit then changes it, and placed on owner in state,
// as PlacementMaterializing claims it for a start or a rehydration.
func claimedBranchFixture(t *testing.T, owner string, state cluster.PlacementState, edit func(*ttcbundle.BranchInfo)) (*runtimeBackend, *cluster.PlacementStore) {
	t.Helper()
	b, _ := failedStartFixture(t, "", func(info *ttcbundle.ContainerInfo) {
		main := &info.Branches[0]
		main.PublicationID, main.StorageState, main.NodeID = "publication-old", "shared", "node-a"
		if edit != nil {
			edit(main)
		}
	})
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "demo", BranchID: defaultBranchID, PhysicalContainer: "demo", PhysicalBranch: defaultBranchID,
		OwnerNode: owner, OwnerIncarnation: "inc", State: state,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	b.nodeID = "node-a"
	b.distributedSource = &distributedSourceRuntime{placements: placements, transactions: &listedTransactions{}}
	return b, placements
}

// claimedBranchRecord is the record of claimedBranchFixture's branch.
func claimedBranchRecord(t *testing.T, b *runtimeBackend) ttcbundle.BranchInfo {
	t.Helper()
	info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := persistentBranchInfo(info, defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	return branch
}

// checkClaimReleased checks that the claim of claimedBranchFixture's branch
// was released, in the authority and in the branch's record, if release, and
// otherwise that the claim is kept and the record's owner is as it was before.
func checkClaimReleased(t *testing.T, name string, b *runtimeBackend, placements *cluster.PlacementStore, before ttcbundle.BranchInfo, release bool) {
	t.Helper()
	record, err := placements.Lookup("demo", defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if unplaced := record.State == cluster.PlacementUnplaced && record.OwnerNode == ""; unplaced != release {
		t.Errorf("%s: placement %s on %q, want it unplaced %t", name, record.State, record.OwnerNode, release)
	}
	branch := claimedBranchRecord(t, b)
	if release && (!branch.Unplaced || branch.NodeID != "") {
		t.Errorf("%s: record on %q, unplaced %t, want it unplaced", name, branch.NodeID, branch.Unplaced)
	}
	if !release && (branch.Unplaced != before.Unplaced || branch.NodeID != before.NodeID) {
		t.Errorf("%s: record on %q, unplaced %t, want it on %q, unplaced %t, as before", name, branch.NodeID, branch.Unplaced, before.NodeID, before.Unplaced)
	}
}

// claimTakenAfterLookup is a placement catalog whose branches node-b claims
// once the first lookup has read the branch's claim, as a node that fenced the
// claim's node takes its placements while a command of that node runs.
type claimTakenAfterLookup struct {
	*cluster.PlacementStore
	t     *testing.T
	taken bool
}

func (p *claimTakenAfterLookup) Lookup(family, branch string) (*cluster.PlacementRecord, error) {
	record, err := p.PlacementStore.Lookup(family, branch)
	if err != nil || p.taken {
		return record, err
	}
	p.taken = true
	now := time.Now()
	unplaced, err := p.PlacementStore.Unplace(family, branch, record.OwnerNode, record.OwnerIncarnation, record.Generation, now)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.PlacementStore.ClaimUnplaced(family, branch, "node-b", "inc-b", record.PhysicalContainer, record.PhysicalBranch, unplaced.Generation, cluster.PlacementMaterializing, now); err != nil {
		p.t.Fatal(err)
	}
	return record, nil
}

// A start, rehydration or restart of a branch of a cluster that fails once it
// has claimed the branch for its node, as a rehydration on a node whose disk
// is full does, releases the claim of a branch it made nothing of, as a
// drain does. Kept, every other command of the branch waited 90 s and was
// refused, "only lifecycle recovery may retry it", and so was a rehydration
// on another node, "branch is already placed on node ...". Another command's
// claim stays, and so does the claim of a branch that the command changed,
// one that another node holds or took after the release resolved the branch,
// one of a branch placed here, one of a branch that another request's long
// operation is working on, and any of an attached start that ran its branch
// and gave up its locks, which ends with its process's status.
func TestAFailedLifecycleCommandReleasesItsClaim(t *testing.T) {
	dehydrated := func(branch *ttcbundle.BranchInfo) { branch.State = "dehydrated" }
	for _, test := range []struct {
		name  string
		args  []string
		owner string
		state cluster.PlacementState
		edit  func(*ttcbundle.BranchInfo)
		busy  bool
		ran   bool
		// taken has node-b claim the branch once the release's resolution
		// has read node-a's claim.
		taken   bool
		release bool
	}{
		{name: "rehydrate", args: []string{"rehydrate", "demo@main"}, owner: "node-a", edit: dehydrated, release: true},
		{name: "start", args: []string{"start", "demo@main"}, owner: "node-a", release: true},
		{name: "attached start", args: []string{"start", "-ai", "demo@main"}, owner: "node-a", release: true},
		{name: "restart", args: []string{"restart", "--time", "3", "demo@main"}, owner: "node-a", release: true},
		{name: "another command", args: []string{"exec", "demo@main", "true"}, owner: "node-a"},
		{name: "recorded running", args: []string{"start", "demo@main"}, owner: "node-a", edit: func(branch *ttcbundle.BranchInfo) { branch.State = "running" }},
		// A claim of another node's that its record has yet to name.
		{name: "claimed by another node", args: []string{"rehydrate", "demo@main"}, owner: "node-b", edit: func(branch *ttcbundle.BranchInfo) {
			branch.State, branch.NodeID, branch.Unplaced = "dehydrated", "", true
		}},
		{name: "taken after the resolution", args: []string{"rehydrate", "demo@main"}, owner: "node-a", edit: dehydrated, taken: true},
		{name: "placed running", args: []string{"start", "demo@main"}, owner: "node-a", state: cluster.PlacementRunning},
		{name: "worked on", args: []string{"rehydrate", "demo@main"}, owner: "node-a", edit: dehydrated, busy: true},
		{name: "attached start that ran", args: []string{"start", "-a", "demo@main"}, owner: "node-a", ran: true},
	} {
		state := test.state
		if state == "" {
			state = cluster.PlacementMaterializing
		}
		b, placements := claimedBranchFixture(t, test.owner, state, test.edit)
		b.releasedForAttach = test.ran
		if test.taken {
			b.distributedSource.placements = &claimTakenAfterLookup{PlacementStore: placements, t: t}
		}
		if test.busy {
			b.operations = &familyOperations{}
			if err := b.operations.begin(&familyOperation{longOperation: longOperation{branch: defaultBranchID, state: "dehydrating"}, id: "demo", name: "demo", started: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		before := claimedBranchRecord(t, b)
		if err := b.releaseFailedLifecycleClaims(test.args); err != nil {
			t.Errorf("%s: %v", test.name, err)
		}
		checkClaimReleased(t, test.name, b, placements, before, test.release)
	}
}

// recordlessFamilyFixture is failedStartFixture's backend, a cluster node,
// node-a, whose family demo has the placements records, made at the times
// they have, and no record: demo's record is moved to the path returned.
func recordlessFamilyFixture(t *testing.T, records ...cluster.PlacementRecord) (*runtimeBackend, *cluster.PlacementStore, string) {
	t.Helper()
	b, _ := failedStartFixture(t, "", nil)
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if _, err := placements.Create(record, record.UpdatedAt); err != nil {
			t.Fatal(err)
		}
	}
	b.nodeID = "node-a"
	b.distributedSource = &distributedSourceRuntime{placements: placements, transactions: &listedTransactions{}}
	moved := filepath.Join(b.dataRoot, "moved-demo")
	if err := os.Rename(filepath.Join(b.dataRoot, "containers", "demo"), moved); err != nil {
		t.Fatal(err)
	}
	return b, placements, moved
}

// A drain removes a claim its node holds of a branch of a family that nothing
// records any more, as a removal that failed after it deleted the family's
// record leaves one, once the record could have been seen: kept, the drain
// refused it. A claim of a family whose record is seen late, or whose runtime
// has a record, stays, and so does one another node holds.
func TestDrainRemovesAClaimOfAFamilyWithoutARecord(t *testing.T) {
	defer func(wait time.Duration) { authorityVisibleRecordWait = wait }(authorityVisibleRecordWait)
	for _, test := range []struct {
		name  string
		owner string
		// runtime has a runtime of the family a record, which is read before
		// the window is waited out, and late has the family's record seen
		// 0.3 s on.
		runtime bool
		late    bool
		release bool
	}{
		{name: "no record", owner: "node-a", release: true},
		{name: "a runtime's record", owner: "node-a", runtime: true},
		{name: "a record seen late", owner: "node-a", late: true},
		{name: "claimed by another node", owner: "node-b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			authorityVisibleRecordWait = 200 * time.Millisecond
			if test.runtime || test.late {
				authorityVisibleRecordWait = time.Minute
			}
			created := time.Now()
			b, placements, moved := recordlessFamilyFixture(t, cluster.PlacementRecord{
				FamilyID: "demo", BranchID: defaultBranchID, PhysicalContainer: "demo", PhysicalBranch: defaultBranchID,
				OwnerNode: test.owner, OwnerIncarnation: "inc", State: cluster.PlacementMaterializing, UpdatedAt: created,
			})
			if test.runtime {
				bundleDir := filepath.Join(b.dataRoot, "containers", "fork-run", "bundle")
				if err := os.MkdirAll(bundleDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := writeCurrentBundleFixture(filepath.Join(b.dataRoot, "containers", "fork-run", "container.json"), ttcbundle.ContainerInfo{
					ID: "fork-run", Name: "fork-run", BundleDir: bundleDir, State: "exited",
					DistributedFamilyID: "demo", DistributedPhysicalRuntime: true,
					Branches: []ttcbundle.BranchInfo{{ID: "fork-run", State: "exited", StorageState: "shared"}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.late {
				time.AfterFunc(300*time.Millisecond, func() {
					if err := os.Rename(moved, filepath.Join(b.dataRoot, "containers", "demo")); err != nil {
						t.Error(err)
					}
				})
			}
			released, err := b.releaseStaleClaims()
			if err != nil {
				t.Fatal(err)
			}
			waited := time.Since(created)
			if released != test.release {
				t.Errorf("released %t, want %t", released, test.release)
			}
			claim, err := placements.Lookup("demo", defaultBranchID)
			if test.release {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the claim is %+v (%v), want it removed", claim, err)
				}
				if waited < authorityVisibleRecordWait {
					t.Errorf("removed %v after the claim, before the record could have been seen", waited)
				}
			} else if err != nil || claim.State != cluster.PlacementMaterializing || claim.OwnerNode != test.owner {
				t.Errorf("the claim is %+v (%v), want it kept", claim, err)
			}
			if (test.runtime || test.late) && waited > 10*time.Second {
				t.Errorf("the drain took %v", waited)
			}
		})
	}
}

// A removal of a branch of a family that nothing records any more removes the
// branch's placement, all that is left of it, once the record could have been
// seen since the family's placements last changed. One that another node
// holds, or that is placed running, stays, and a branch that is not placed
// does not exist.
func TestRemovingABranchOfAFamilyWithoutARecord(t *testing.T) {
	defer func(wait time.Duration) { authorityVisibleRecordWait = wait }(authorityVisibleRecordWait)
	authorityVisibleRecordWait = 200 * time.Millisecond
	for _, test := range []struct {
		name   string
		branch string
		state  cluster.PlacementState
		owner  string
		// changed has another branch's placement, b1, change as the removal
		// begins, and main's long before.
		changed bool
		err     string
	}{
		{name: "unplaced", state: cluster.PlacementUnplaced},
		{name: "corrupted", state: cluster.PlacementCorrupted},
		{name: "claimed here", state: cluster.PlacementMaterializing, owner: "node-a"},
		{name: "another branch changed since", state: cluster.PlacementUnplaced, changed: true},
		{name: "claimed elsewhere", state: cluster.PlacementMaterializing, owner: "node-b", err: `branch demo@main belongs to cluster node "node-b"`},
		{name: "running here", state: cluster.PlacementRunning, owner: "node-a", err: "branch demo@main is placed running, but its family has no record"},
		{name: "no such branch", branch: "nosuch", state: cluster.PlacementUnplaced, err: `branch "nosuch" does not exist`},
	} {
		t.Run(test.name, func(t *testing.T) {
			created := time.Now()
			main := cluster.PlacementRecord{FamilyID: "demo", FamilyName: "demo", BranchID: defaultBranchID, State: test.state, UpdatedAt: created}
			if test.owner != "" {
				main.PhysicalContainer, main.PhysicalBranch, main.OwnerNode, main.OwnerIncarnation = "demo", defaultBranchID, test.owner, "inc"
			}
			records := []cluster.PlacementRecord{main}
			if test.changed {
				records[0].UpdatedAt = created.Add(-time.Hour)
				records = append(records, cluster.PlacementRecord{FamilyID: "demo", FamilyName: "demo", BranchID: "b1", State: cluster.PlacementUnplaced, UpdatedAt: created})
			}
			b, placements, _ := recordlessFamilyFixture(t, records...)
			branch := test.branch
			if branch == "" {
				branch = defaultBranchID
			}
			err := b.destroy(selector{container: "demo", branch: branch}, false)
			waited := time.Since(created)
			if (err == nil) != (test.err == "") || (err != nil && err.Error() != test.err) {
				t.Errorf("the removal: %v, want %q", err, test.err)
			}
			_, lookupErr := placements.Lookup("demo", defaultBranchID)
			if removed := errors.Is(lookupErr, os.ErrNotExist); removed != (test.err == "") {
				t.Errorf("main's placement removed %t (%v), want %t", removed, lookupErr, test.err == "")
			}
			if test.err == "" && waited < authorityVisibleRecordWait {
				t.Errorf("removed %v after the family's placements last changed, before its record could have been seen", waited)
			}
		})
	}
}

// hiddenRuntimeFixture is a cluster node's backend with a family whose main
// branch runs in a hidden runtime of the family, fork-run, which runsc runs.
func hiddenRuntimeFixture(t *testing.T) (b *runtimeBackend, family, run selector) {
	t.Helper()
	root := t.TempDir()
	local := t.TempDir()
	write := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		bundleDir := filepath.Join(root, "containers", info.ID, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		info.BundleDir = bundleDir
		if err := writeCurrentBundleFixture(filepath.Join(root, "containers", info.ID, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	family = selector{container: "family", branch: defaultBranchID}
	run = selector{container: "fork-run", branch: "fork-run"}
	write(ttcbundle.ContainerInfo{
		ID: family.container, Name: "web", State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: family.branch, NodeID: "node-a", State: "running", StorageState: "local"}},
	})
	write(ttcbundle.ContainerInfo{
		ID: run.container, Name: run.container, State: "running",
		DistributedFamilyID: family.container, DistributedPhysicalRuntime: true,
		Branches: []ttcbundle.BranchInfo{{ID: run.branch, NodeID: "node-a", State: "running", StorageState: "local"}},
	})
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: family.container, FamilyName: "web", BranchID: family.branch,
		PhysicalContainer: run.container, PhysicalBranch: run.branch,
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// runsc has only the runtime that runs the branch.
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
[ "$3" = list ] && { printf '[{"id":"fork-run","pid":%s,"status":"running"}]\n' "$PPID"; exit 0; }
[ "$3" = timetravel ] && [ "$4" = fork-run ] && [ "$5" = branches ] && { echo '[{"ID":"fork-run","State":"running"}]'; exit 0; }
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	b = &runtimeBackend{
		root: filepath.Join(local, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{placements: placements},
	}
	return b, family, run
}

// TestFinalizeObservedInitExitOfAnotherRuntime checks that the wait status a
// family's record keeps of the init its own runtime ran last is not taken for
// the exit of the init that another runtime of the family runs the branch in
// since, as a start runs it in a hidden runtime: finalized, it marked the
// running branch exited, and its discard ended that runtime.
func TestFinalizeObservedInitExitOfAnotherRuntime(t *testing.T) {
	b, family, run := hiddenRuntimeFixture(t)
	store := b.containerStore()
	// The family's own runtime was killed under the init it ran last.
	paths, err := store.BranchConsolePaths(family.container, family.branch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.WaitStatus), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.WaitStatus, []byte(strconv.FormatUint(uint64(syscall.SIGKILL), 10)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// The runtime that runs the branch is its own: the exits of its inits
	// are the branch's.
	if resolved, _, err := b.resolveSelector(run); err != nil || resolved != run {
		t.Fatalf("resolveSelector(%s) = %s, %v, want itself", run, resolved, err)
	}
	changed, err := b.finalizeObservedInitExit(family)
	if err != nil {
		t.Errorf("finalizeObservedInitExit: %v", err)
	}
	if changed {
		t.Error("the exit of an init of another runtime was finalized")
	}
	for _, target := range []selector{family, run} {
		info, err := store.LoadRuntimeContainer(target.container)
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, target.branch)
		if err != nil {
			t.Fatal(err)
		}
		if branch.State != "running" || branch.ExitStatus != nil {
			status := "none"
			if branch.ExitStatus != nil {
				status = strconv.Itoa(*branch.ExitStatus)
			}
			t.Errorf("running branch %s became %q with status %s", target, branch.State, status)
		}
	}
	if _, err := os.Stat(paths.WaitStatus); !os.IsNotExist(err) {
		t.Errorf("the status of the other runtime's init remains: %v", err)
	}
}

// TestRecordWaitStateEndsTheBranchAnotherRuntimeRuns checks that the exit of
// the init of a branch that a hidden runtime of its family runs ends the
// family's record of the branch, with the init's status: left running, the
// record was found without its runtime, and the branch recorded killed with
// it, status 137.
func TestRecordWaitStateEndsTheBranchAnotherRuntimeRuns(t *testing.T) {
	b, family, run := hiddenRuntimeFixture(t)
	store := b.containerStore()
	b.recordWaitState(run, 3<<8)
	for _, target := range []selector{run, family} {
		info, err := store.LoadRuntimeContainer(target.container)
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, target.branch)
		if err != nil {
			t.Fatal(err)
		}
		if branch.State != "exited" || branch.ExitStatus == nil || *branch.ExitStatus != 3 {
			status := "none"
			if branch.ExitStatus != nil {
				status = strconv.Itoa(*branch.ExitStatus)
			}
			t.Errorf("branch %s is %q with status %s, want exited with 3", target, branch.State, status)
		}
	}
}

// TestRecordWaitStateOfABranchTheFamilyRecordLacks checks that the exit of
// the init of a remote fork, which its hidden runtime's record alone holds,
// and of a migrated branch, which the family's record holds by its physical
// name, is recorded there without a warning: recorded in the family's record
// by its logical name too, each warned `branch "x" is not recorded`.
func TestRecordWaitStateOfABranchTheFamilyRecordLacks(t *testing.T) {
	b, family, _ := hiddenRuntimeFixture(t)
	store := b.containerStore()
	fork := selector{container: "fork-x", branch: "x"}
	migrated := selector{container: family.container, branch: "mig-y"}
	bundleDir := filepath.Join(b.dataRoot, "containers", fork.container, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(b.dataRoot, "containers", fork.container, "container.json"), ttcbundle.ContainerInfo{
		ID: fork.container, Name: fork.container, State: "running", BundleDir: bundleDir,
		DistributedFamilyID: family.container, DistributedPhysicalRuntime: true,
		Branches: []ttcbundle.BranchInfo{{ID: fork.branch, NodeID: "node-a", State: "running", StorageState: "local"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordBranch(family.container, ttcbundle.BranchInfo{
		ID: migrated.branch, FilesystemBranch: migrated.branch, NodeID: "node-a", State: "running", StorageState: "local", DistributedMigration: true,
	}); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(b.dataRoot, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, placement := range []cluster.PlacementRecord{
		{BranchID: "x", PhysicalContainer: fork.container, PhysicalBranch: fork.branch},
		{BranchID: "y", PhysicalContainer: migrated.container, PhysicalBranch: migrated.branch},
	} {
		placement.FamilyID, placement.FamilyName = family.container, "web"
		placement.OwnerNode, placement.OwnerIncarnation, placement.State = "node-a", "inc-a", cluster.PlacementRunning
		if _, err := placements.Create(placement, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []selector{fork, migrated} {
		var stderr bytes.Buffer
		b.stderr = &stderr
		b.recordWaitState(target, 3<<8)
		if stderr.Len() != 0 {
			t.Errorf("the exit of %s warned: %s", target, stderr.String())
		}
		info, err := store.LoadRuntimeContainer(target.container)
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, target.branch)
		if err != nil {
			t.Fatal(err)
		}
		if branch.State != "exited" || branch.ExitStatus == nil || *branch.ExitStatus != 3 {
			t.Errorf("branch %s is %q with status %v, want exited with 3", target, branch.State, branch.ExitStatus)
		}
	}
}

// TestLogicalBranchesHideTheExitOfABranchPlacedToRun checks that a branch
// placed to run shows no exit: its record's is of an earlier init, as one
// that another runtime of its family ran. A branch placed whose exit the
// authority records, as a stop's is until its publication unplaces the
// branch, shows its record's.
func TestLogicalBranchesHideTheExitOfABranchPlacedToRun(t *testing.T) {
	status, exited := 137, time.Now()
	infos := []ttcbundle.BranchInfo{
		{ID: "main", State: "exited", ExitStatus: &status, ExitedAt: &exited},
		{ID: "cold", State: "exited", ExitStatus: &status, ExitedAt: &exited},
		{ID: "stopped", State: "exited", ExitStatus: &status, ExitedAt: &exited},
	}
	placements := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "fork-run", PhysicalBranch: "fork-run", OwnerNode: "node-a", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "cold", State: cluster.PlacementUnplaced},
		{FamilyID: "family", BranchID: "stopped", PhysicalContainer: "family", PhysicalBranch: "stopped", OwnerNode: "node-a", State: cluster.PlacementRunning},
	}
	for _, branch := range logicalPersistentBranchInfos(infos, placements, nil, "family", map[string]bool{"stopped": true}) {
		hidden := branch.ExitStatus == nil && branch.ExitedAt == nil
		if want := branch.ID == "main"; hidden != want {
			t.Errorf("branch %s (%s): exit hidden %t, want %t", branch.ID, branch.State, hidden, want)
		}
	}
}

// exitedBranches finds, by family, the branches an authority records
// exited, and nothing without the authority's records.
func TestExitedBranches(t *testing.T) {
	if exited := exitedBranches(nil); exited != nil {
		t.Errorf("exitedBranches(nil) = %v, want nil", exited)
	}
	snapshot := &cluster.AuthorityState{Branches: map[string]cluster.BranchAuthority{
		"a": {FamilyID: "web", BranchID: "main", Lifecycle: "running"},
		"b": {FamilyID: "web", BranchID: "y", Lifecycle: "exited"},
		"c": {FamilyID: "db", BranchID: "main", Lifecycle: "exited"},
		"d": {FamilyID: "db", BranchID: "cold", Lifecycle: "dehydrated"},
	}}
	want := map[string]map[string]bool{"web": {"y": true}, "db": {"main": true}}
	if got := exitedBranches(snapshot); !reflect.DeepEqual(got, want) {
		t.Errorf("exitedBranches = %v, want %v", got, want)
	}
}

// An exit in a family a long operation works on is left to the operation;
// reconciliation finalizes it once the operation is over.
func TestReconcileLeavesTheExitsOfABusyFamily(t *testing.T) {
	b, store := observedInitExitFixture(t)
	var operations familyOperations
	op := &familyOperation{id: "demo", name: "demo", longOperation: longOperation{branch: defaultBranchID, state: "stopping"}}
	if err := operations.begin(op); err != nil {
		t.Fatal(err)
	}
	b.operations = &operations
	state := func() string {
		t.Helper()
		info, err := store.LoadContainer("demo")
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, defaultBranchID)
		if err != nil {
			t.Fatal(err)
		}
		return branch.State
	}
	if err := b.reconcileObservedInitExits(); err != nil {
		t.Fatalf("reconcileObservedInitExits: %v", err)
	}
	if got := state(); got != "running" {
		t.Fatalf("reconciliation finalized an exit in a busy family: branch state=%q", got)
	}
	operations.end(op)
	if err := b.reconcileObservedInitExits(); err != nil {
		t.Fatalf("reconcileObservedInitExits: %v", err)
	}
	if got := state(); got != "exited" {
		t.Fatalf("branch state=%q once the family was idle, want exited", got)
	}
}

func TestFinalizeObservedInitExitSkipsCommittedColdPhysicalRecord(t *testing.T) {
	dataRoot := t.TempDir()
	containerDir := filepath.Join(dataRoot, "containers", "physical")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "physical", Name: "logical", BundleDir: bundleDir, State: "dehydrated",
		Branches: []ttcbundle.BranchInfo{{
			ID: "private", State: "dehydrated", StorageState: "shared",
			PublicationID: "publication-1", StorageManifest: "cold/manifest.json",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	changed, err := b.finalizeObservedInitExit(selector{container: "physical", branch: "private"})
	if err != nil {
		t.Fatalf("finalizeObservedInitExit: %v", err)
	}
	if changed {
		t.Fatal("committed cold branch was treated as a newly exited runtime")
	}
}

func TestStopContainerConsoleDrainsRemovesInactiveFollower(t *testing.T) {
	dataRoot := t.TempDir()
	base := filepath.Join(dataRoot, "containers", "demo", "console", "exec", "main", "exec-test")
	if err := os.MkdirAll(filepath.Dir(base), 0700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		base + ".lock":        "",
		base + ".pid":         "2147483647\n",
		base + ".wait-status": "0\n",
	} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := runtimeBackend{dataRoot: dataRoot}
	if err := b.stopContainerConsoleDrains("demo"); err != nil {
		t.Fatalf("stopContainerConsoleDrains: %v", err)
	}
	for _, path := range []string{base + ".pid", base + ".wait-status"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%q still exists or could not be inspected: %v", path, err)
		}
	}
}

func TestVerifyCgroupV2Resources(t *testing.T) {
	const pid = 4242
	root := t.TempDir()
	dir := filepath.Join(root, "user.slice", "ttc", "demo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	memory := int64(256 * 1024 * 1024)
	quota := int64(150000)
	period := uint64(100000)
	shares := uint64(512)
	resources := &specs.LinuxResources{
		Memory: &specs.LinuxMemory{Limit: &memory},
		CPU:    &specs.LinuxCPU{Quota: &quota, Period: &period, Shares: &shares},
	}
	write("cgroup.procs", "7\n4242\n")
	write("memory.max", "268435456\n")
	write("cpu.max", "150000 100000\n")
	write("cpu.weight", "20\n")
	membership := []byte("0::/user.slice/ttc/demo\n")
	if err := verifyCgroupV2Resources(pid, membership, root, "ttc/demo", resources); err != nil {
		t.Fatalf("verifyCgroupV2Resources: %v", err)
	}

	write("memory.max", "max\n")
	if err := verifyCgroupV2Resources(pid, membership, root, "ttc/demo", resources); err == nil || !strings.Contains(err.Error(), "memory.max") {
		t.Fatalf("wrong memory.max error=%v", err)
	}
	write("memory.max", "268435456\n")
	if err := verifyCgroupV2Resources(pid, []byte("1:cpu:/legacy\n"), root, "ttc/demo", resources); err == nil || !strings.Contains(err.Error(), "unified cgroup v2") {
		t.Fatalf("missing cgroup v2 error=%v", err)
	}
	if err := verifyCgroupV2Resources(pid, membership, root, "ttc/other", resources); err == nil || !strings.Contains(err.Error(), "want suffix") {
		t.Fatalf("wrong cgroup path error=%v", err)
	}
	write("cgroup.procs", "7\n")
	if err := verifyCgroupV2Resources(pid, membership, root, "ttc/demo", resources); err == nil || !strings.Contains(err.Error(), "is not a member") {
		t.Fatalf("missing PID error=%v", err)
	}
}

func TestPreflightCgroupV2Delegation(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "delegated")
	leaf := filepath.Join(parent, "daemon")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		filepath.Join(root, "cgroup.controllers"):       "cpu memory pids\n",
		filepath.Join(parent, "cgroup.controllers"):     "cpu memory\n",
		filepath.Join(parent, "cgroup.subtree_control"): "+cpu +memory\n",
	} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	proc := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(proc, []byte("0::/delegated/daemon\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := preflightCgroupV2Delegation(proc, root, []string{"cpu", "memory"}); err != nil {
		t.Fatalf("preflightCgroupV2Delegation: %v", err)
	}
	// A cgroup whose controls the user cannot write is not delegated to it;
	// root writes them whatever their mode.
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(parent, "cgroup.subtree_control"), 0400); err != nil {
			t.Fatal(err)
		}
		if err := preflightCgroupV2Delegation(proc, root, []string{"memory"}); err == nil || !strings.Contains(err.Error(), "Delegate=yes") {
			t.Fatalf("non-delegated preflight error=%v", err)
		}
		if err := os.Chmod(filepath.Join(parent, "cgroup.subtree_control"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := preflightCgroupV2Delegation(proc, root, []string{"io"}); err == nil || !strings.Contains(err.Error(), `controller "io"`) {
		t.Fatalf("missing-controller preflight error=%v", err)
	}
}

// A sandbox with no cgroup of its own in its spec, a family with no hard
// limits, stays in the daemon's cgroup rather than runsc's default at the root
// of the hierarchy, outside any limit of the daemon's; one with a cgroup keeps
// runsc's placement, and the arguments given are left as they were.
func TestWithoutOwnCgroup(t *testing.T) {
	bundle := func(t *testing.T, spec *specs.Spec) string {
		t.Helper()
		dir := t.TempDir()
		if spec != nil {
			data, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	configured := make([]string, 2, 8)
	configured[0], configured[1] = "--root", "/runtime"
	got := withoutOwnCgroup(configured, bundle(t, &specs.Spec{Linux: &specs.Linux{}}))
	if want := []string{"--root", "/runtime", "--ignore-cgroups=true"}; !slices.Equal(got, want) {
		t.Errorf("withoutOwnCgroup() without a cgroup = %q; want %q", got, want)
	}
	if extended := configured[:3]; extended[2] != "" {
		t.Errorf("withoutOwnCgroup() wrote %q into the caller's arguments", extended[2])
	}
	if got := withoutOwnCgroup(configured, bundle(t, &specs.Spec{})); !slices.Contains(got, "--ignore-cgroups=true") {
		t.Errorf("withoutOwnCgroup() of a spec without Linux = %q; want --ignore-cgroups", got)
	}
	limited := &specs.Spec{Linux: &specs.Linux{CgroupsPath: "ttc/abc"}}
	if got := withoutOwnCgroup(configured, bundle(t, limited)); !slices.Equal(got, configured) {
		t.Errorf("withoutOwnCgroup() with a cgroup = %q; want %q", got, configured)
	}
	if got := withoutOwnCgroup(configured, bundle(t, nil)); !slices.Equal(got, configured) {
		t.Errorf("withoutOwnCgroup() without a spec = %q; want %q", got, configured)
	}
}

func TestPreflightHostResourceLimitsRefusesHardLimitsOnMacOS(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only: Linux preflight depends on the host's cgroups")
	}
	limit := int64(1 << 30)
	spec := specs.Spec{Linux: &specs.Linux{
		CgroupsPath: "ttc/test",
		Resources:   &specs.LinuxResources{Memory: &specs.LinuxMemory{Limit: &limit}},
	}}
	data, err := json.Marshal(&spec)
	if err != nil {
		t.Fatal(err)
	}
	bundle := t.TempDir()
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := preflightHostResourceLimits(bundle); err == nil || !strings.Contains(err.Error(), "macOS") {
		t.Fatalf("preflight of a hard memory limit on macOS: %v, want a refusal that names macOS", err)
	}
	spec.Linux.Resources = &specs.LinuxResources{}
	if data, err = json.Marshal(&spec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := preflightHostResourceLimits(bundle); err != nil {
		t.Fatalf("preflight without hard limits on macOS: %v", err)
	}
}

func TestClientDoesNotAcceptStorageOrDirectOptions(t *testing.T) {
	for _, option := range []string{"--root=/runtime", "--runsc=/ttcd", "--data-root=/data", "--direct"} {
		if _, _, _, err := parseGlobalOptions([]string{option, "ps"}, io.Discard); err == nil {
			t.Fatalf("legacy client option %q was accepted", option)
		}
	}
}

func TestUnsafeNoHostIsolationRequiresExplicitOptIn(t *testing.T) {
	opts, remaining, done, err := parseGlobalOptions([]string{"run", "busybox"}, io.Discard)
	if err != nil || done || opts.unsafeNoHostIsolation || !reflect.DeepEqual(remaining, []string{"run", "busybox"}) {
		t.Fatalf("default options=(%+v, %q, %t, %v), want hardened launch", opts, remaining, done, err)
	}
	opts, remaining, done, err = parseGlobalOptions([]string{"--unsafe-no-host-isolation", "run", "busybox"}, io.Discard)
	if err != nil || done || !opts.unsafeNoHostIsolation || !reflect.DeepEqual(remaining, []string{"run", "busybox"}) {
		t.Fatalf("unsafe options=(%+v, %q, %t, %v), want explicit opt-in", opts, remaining, done, err)
	}

	// The dentry cache is sized from this process's descriptor limit, so what
	// it should be is asked for rather than written down.
	dcache := []string(nil)
	if size, known := dentryCacheSize(); known {
		dcache = []string{"--dcache=" + strconv.Itoa(size)}
	}
	// On systrap, private pages go in address order; on systrap and KVM,
	// the Sentry keeps the family within its memory limit.
	if defaultRuntimePlatform == "systrap" {
		dcache = append(dcache, "--memory-homes=true", "--sentry-oom-kill=true")
	}
	wantHardened := append([]string{"--root", "/runtime", "--platform=" + defaultRuntimePlatform, "--panic-log=/runtime/sentry-panic.log", "--rootless=true", "--network=none", "--directfs=false", "--allow-suid=true", "--overlay2=all:memory", "--memory-file-huge-tmpfs=true"}, dcache...)
	if got := (&runtimeBackend{root: "/runtime"}).configuredRunscArgs(); !reflect.DeepEqual(got, wantHardened) {
		t.Errorf("hardened runsc args=%q, want %q", got, wantHardened)
	}
	wantHost := append([]string{"--root", "/runtime", "--platform=" + defaultRuntimePlatform, "--panic-log=/runtime/sentry-panic.log", "--rootless=true", "--network=host", "--directfs=false", "--allow-suid=true", "--overlay2=all:memory", "--memory-file-huge-tmpfs=true"}, dcache...)
	if got := (&runtimeBackend{root: "/runtime"}).configuredRunscArgsForNetwork("host"); !reflect.DeepEqual(got, wantHost) {
		t.Errorf("host-network runsc args=%q, want %q", got, wantHost)
	}
	wantTTCNAT := append(append([]string{"--root", "/runtime", "--platform=" + defaultRuntimePlatform, "--panic-log=/runtime/sentry-panic.log", "--rootless=true", "--network=ttc", "--directfs=false", "--allow-suid=true", "--overlay2=all:memory", "--memory-file-huge-tmpfs=true"}, dcache...), "--ttc-network-nat=true")
	if got := (&runtimeBackend{root: "/runtime"}).configuredRunscArgsForNetworkNAT("ttc", true); !reflect.DeepEqual(got, wantTTCNAT) {
		t.Errorf("TTC NAT runsc args=%q, want %q", got, wantTTCNAT)
	}
	wantCustomNIC := append(append([]string(nil), wantTTCNAT...), "--ttc-network-ip=192.0.2.44", "--ttc-network-mac=02:aa:bb:cc:dd:ee", "--ttc-network-interface=eth1")
	if got := (&runtimeBackend{root: "/runtime"}).configuredRunscArgsForNetworkConfig("ttc", true, "192.0.2.44", "02:aa:bb:cc:dd:ee", "eth1"); !reflect.DeepEqual(got, wantCustomNIC) {
		t.Errorf("TTC custom NIC runsc args=%q, want %q", got, wantCustomNIC)
	}
	wantUnsafe := append([]string{
		"--root", "/runtime", "--platform=" + defaultRuntimePlatform, "--panic-log=/runtime/sentry-panic.log", "--rootless=false", "--unsafe-no-host-isolation=true",
		"--network=none", "--directfs=false", "--allow-suid=true", "--overlay2=all:memory", "--memory-file-huge-tmpfs=true",
	}, dcache...)
	if got := (&runtimeBackend{root: "/runtime", unsafeNoHostIsolation: true}).configuredRunscArgs(); !reflect.DeepEqual(got, wantUnsafe) {
		t.Errorf("unsafe runsc args=%q, want %q", got, wantUnsafe)
	}
	wantUnsafeControl := []string{"--root", "/runtime", "--rootless=false", "--unsafe-no-host-isolation=true"}
	if got := (&runtimeBackend{root: "/runtime", unsafeNoHostIsolation: true}).runtimeControlArgs(); !reflect.DeepEqual(got, wantUnsafeControl) {
		t.Errorf("unsafe runsc control args=%q, want %q", got, wantUnsafeControl)
	}
	wantOldKernel := append(append([]string(nil), wantHardened...), "--gso=false")
	if got := (&runtimeBackend{root: "/runtime", disableHostGSO: true}).configuredRunscArgs(); !reflect.DeepEqual(got, wantOldKernel) {
		t.Errorf("old-kernel runsc args=%q, want %q", got, wantOldKernel)
	}
	var wantKVM []string
	for _, arg := range wantHardened {
		if arg != "--memory-homes=true" && arg != "--sentry-oom-kill=true" {
			wantKVM = append(wantKVM, arg)
		}
	}
	wantKVM[2] = "--platform=kvm"
	// A cluster whose nodes need no CPUID faulting runs systrap without
	// syscall patching; KVM has none.
	wantUnpatched := append(append([]string(nil), wantKVM...), "--memory-homes=true", "--sentry-oom-kill=true", "--systrap-disable-syscall-patching=true")
	wantUnpatched[2] = "--platform=systrap"
	// Under KVM, whose private pages have no homes, the Sentry keeps the
	// family within its memory limit too.
	wantKVM = append(wantKVM, "--sentry-oom-kill=true")
	if got := (&runtimeBackend{root: "/runtime", runtimePlatform: "kvm"}).configuredRunscArgs(); !reflect.DeepEqual(got, wantKVM) {
		t.Errorf("KVM runsc args=%q, want %q", got, wantKVM)
	}
	if got := (&runtimeBackend{root: "/runtime", runtimePlatform: "systrap", disableSyscallPatching: true}).configuredRunscArgs(); !reflect.DeepEqual(got, wantUnpatched) {
		t.Errorf("unpatched systrap runsc args=%q, want %q", got, wantUnpatched)
	}
	if got := (&runtimeBackend{root: "/runtime", runtimePlatform: "kvm", disableSyscallPatching: true}).configuredRunscArgs(); !reflect.DeepEqual(got, wantKVM) {
		t.Errorf("KVM runsc args without syscall patching=%q, want %q", got, wantKVM)
	}
	// A family run with --no-syscall-patching runs systrap without them,
	// once whatever the daemon's choice, and KVM as ever.
	unpatched := ttcbundle.ContainerInfo{NetworkMode: "none", NoSyscallPatching: true}
	for _, b := range []*runtimeBackend{
		{root: "/runtime", runtimePlatform: "systrap"},
		{root: "/runtime", runtimePlatform: "systrap", disableSyscallPatching: true},
	} {
		if got := b.familyRunscArgs(unpatched); !reflect.DeepEqual(got, wantUnpatched) {
			t.Errorf("runsc args of a family without syscall patching, of a daemon disabling them %t=%q, want %q", b.disableSyscallPatching, got, wantUnpatched)
		}
	}
	if got := (&runtimeBackend{root: "/runtime", runtimePlatform: "kvm"}).familyRunscArgs(unpatched); !reflect.DeepEqual(got, wantKVM) {
		t.Errorf("KVM runsc args of a family without syscall patching=%q, want %q", got, wantKVM)
	}
	if got := (&runtimeBackend{root: "/runtime", runtimePlatform: "systrap"}).familyRunscArgs(ttcbundle.ContainerInfo{NetworkMode: "none"}); slices.Contains(got, "--systrap-disable-syscall-patching=true") {
		t.Errorf("runsc args of a family with syscall patching=%q", got)
	}
	// A family made with cgroup v2 boots and restores with it; one made
	// before keeps cgroup v1.
	for _, cgroupV2 := range []bool{false, true} {
		got := (&runtimeBackend{root: "/runtime"}).familyRunscArgs(ttcbundle.ContainerInfo{NetworkMode: "none", CgroupV2: cgroupV2})
		if slices.Contains(got, "--in-sandbox-cgroup=v2") != cgroupV2 {
			t.Errorf("runsc args of a family with cgroup v2 %t=%q", cgroupV2, got)
		}
	}
	// A daemon's sandboxes write the warnings of their users into its log.
	if got := (&runtimeBackend{root: "/runtime", daemonSocket: "/data/ttcd.sock"}).configuredRunscArgs(); !slices.Contains(got, "--warning-log=/data/ttcd.log") {
		t.Errorf("runsc args of a daemon's sandboxes=%q, want its log for their warnings", got)
	}
}

// The cache a sandbox is allowed fits in the descriptors it will be given.
//
// This is the whole of the fix: a login node hands its processes 8191
// descriptors and no more, the gofer spends close to two of them on every
// dentry the sentry holds, and the per-mount default of a thousand each meant a
// seven-mount sandbox was permitted a cache it could not pay for. It reached
// EMFILE with its caches still filling, and a gofer at EMFILE never recovers —
// nothing evicts on a descriptor shortage.
func TestTheDentryCacheFitsInTheDescriptorsTheGoferWillHave(t *testing.T) {
	size, known := dentryCacheSize()
	if !known {
		t.Skip("this process cannot read its own descriptor limit")
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	// What a full cache costs the gofer, against what the gofer has. The
	// margin is the point: the other half is for the files the workload is
	// holding open, which are not cache and cannot be evicted.
	cost := size * goferFDsPerDentry
	if uint64(cost) >= limit.Cur && size < maxDentryCache {
		t.Fatalf("a full cache of %d dentries costs %d descriptors of %d", size, cost, limit.Cur)
	}
	if size < minDentryCache {
		t.Fatalf("cache of %d dentries is too small to be worth having", size)
	}
	if size > maxDentryCache {
		t.Fatalf("cache of %d dentries is past the ceiling of %d", size, maxDentryCache)
	}
}

// The sandbox is told the size, so that one cache serves every mount.
//
// Without the flag the sentry gives each mount its own thousand, which is what
// made the budget grow with the number of things mounted rather than staying
// inside what the gofer can hold.
func TestTheSandboxIsGivenOneCacheForAllOfItsMounts(t *testing.T) {
	size, known := dentryCacheSize()
	if !known {
		t.Skip("this process cannot read its own descriptor limit")
	}
	args := (&runtimeBackend{root: "/runtime"}).configuredRunscArgs()
	want := "--dcache=" + strconv.Itoa(size)
	for _, arg := range args {
		if arg == want {
			return
		}
	}
	t.Fatalf("runsc args %q do not carry %q", args, want)
}

func TestDehydrationNetworkArgs(t *testing.T) {
	none, err := dehydrationNetworkArgs(ttcbundle.ContainerInfo{NetworkMode: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if !none.IsRestore || len(none.LoopbackLinks) != 1 || none.TimeTravel != nil {
		t.Fatalf("none network args=%+v", none)
	}
	ttc, err := dehydrationNetworkArgs(ttcbundle.ContainerInfo{
		NetworkMode: "ttc", NetworkNAT: true, NetworkIP: "192.0.2.44", NetworkMAC: "02:aa:bb:cc:dd:ee",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ttc.TimeTravel == nil || !ttc.TimeTravel.NAT || ttc.TimeTravel.GuestIP.String() != "192.0.2.44" {
		t.Fatalf("ttc network args=%+v", ttc)
	}
	if got := ttc.TimeTravel.GuestMAC.String(); got != "02:aa:bb:cc:dd:ee" {
		t.Fatalf("restored MAC=%q", got)
	}
	// Records from before the interface's name was recorded keep ttc0.
	if got := ttc.TimeTravel.InterfaceName; got != "ttc0" {
		t.Fatalf("restored interface of a legacy record=%q, want ttc0", got)
	}
	named, err := dehydrationNetworkArgs(ttcbundle.ContainerInfo{NetworkMode: "ttc", NetworkInterface: "eth1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := named.TimeTravel.InterfaceName; got != "eth1" {
		t.Fatalf("restored interface=%q, want eth1", got)
	}
	if _, err := dehydrationNetworkArgs(ttcbundle.ContainerInfo{NetworkMode: "host"}); err == nil {
		t.Fatal("host network unexpectedly accepted for process-free restore")
	}
}

func TestRemoveConsumedRehydrationPageSource(t *testing.T) {
	for _, test := range []struct {
		name      string
		branch    string
		transient bool
	}{
		{name: "durable dehydration image", branch: "main"},
		{name: "named capture directory", branch: "fresh", transient: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dataRoot := t.TempDir()
			containerID := "container-id"
			memoryRoot := filepath.Join(dataRoot, "containers", containerID, "memory")
			encodedBranch := hex.EncodeToString([]byte(test.branch))
			sourceDir := filepath.Join(memoryRoot, "dehydrated", encodedBranch)
			if test.transient {
				sourceDir = filepath.Join(memoryRoot, ".capture-test")
			}
			if err := os.MkdirAll(sourceDir, 0700); err != nil {
				t.Fatal(err)
			}
			snapshotPath := filepath.Join(sourceDir, "memory-0000.snapshot")
			if err := os.WriteFile(snapshotPath, []byte("lazy page data"), 0600); err != nil {
				t.Fatal(err)
			}
			openSnapshot, err := os.Open(snapshotPath)
			if err != nil {
				t.Fatal(err)
			}
			defer openSnapshot.Close()

			var stderr bytes.Buffer
			b := &runtimeBackend{dataRoot: dataRoot, stderr: &stderr}
			branch := ttcbundle.BranchInfo{ID: test.branch, FilesystemBranch: test.branch}
			argument := sourceDir
			if !test.transient {
				argument = ""
			}
			b.retainRehydrationPageSource(containerID, branch, argument)
			if stderr.Len() != 0 {
				t.Fatalf("removing page source warned: %s", stderr.String())
			}
			if _, err := os.Lstat(sourceDir); !os.IsNotExist(err) {
				t.Fatalf("source directory still exists: %v", err)
			}
			got, err := io.ReadAll(openSnapshot)
			if err != nil || string(got) != "lazy page data" {
				t.Fatalf("open snapshot after unlink=(%q, %v)", got, err)
			}

			// Cleanup is idempotent after the source has been removed.
			b.retainRehydrationPageSource(containerID, branch, argument)
			if stderr.Len() != 0 {
				t.Fatalf("repeated cleanup warned: %s", stderr.String())
			}
		})
	}
}

func TestRunConfiguredCommandDoesNotInheritCallerPipes(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
echo discarded-output
echo launch-diagnostic >&2
sleep 60 &
echo $! >"$0.pid"
exit 0
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	var stdout, stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, stdout: &stdout, stderr: &stderr}
	started := time.Now()
	status, err := b.runConfiguredCommand("start", "demo")
	if pidBytes, readErr := os.ReadFile(runsc + ".pid"); readErr == nil {
		if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidBytes))); parseErr == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	// The descendant sleeps for a minute, so 20 seconds is a generous
	// allowance for a heavily loaded host while still proving that launch did
	// not wait for it.
	if elapsed := time.Since(started); elapsed >= 20*time.Second {
		t.Fatalf("launch waited %v for a descendant holding stdio", elapsed)
	}
	if err != nil || status != 0 {
		t.Fatalf("launch returned status=%d err=%v", status, err)
	}
	if stdout.Len() != 0 {
		t.Errorf("runsc launch stdout leaked to container output: %q", stdout.String())
	}
	if got, want := stderr.String(), "launch-diagnostic\n"; got != want {
		t.Errorf("runsc launch diagnostic=%q, want %q", got, want)
	}
}

func TestRuntimeDiagnostics(t *testing.T) {
	dataRoot := t.TempDir()
	b := &runtimeBackend{dataRoot: dataRoot}
	if !runtimeDiagnosticsPerContainer {
		configured, err := b.withRuntimeDiagnostics([]string{"--root", "/runtime"}, "container-id")
		if err != nil || !reflect.DeepEqual(configured, []string{"--root", "/runtime"}) {
			t.Fatalf("diagnostic arguments=%q, %v, want the runtime root's log alone", configured, err)
		}
		return
	}
	configured, err := b.withRuntimeDiagnostics([]string{"--root", "/runtime"}, "container-id")
	if err != nil {
		t.Fatal(err)
	}
	panicLog := filepath.Join(dataRoot, "containers", "container-id", "runtime", "panic.log")
	want := []string{"--root", "/runtime", "--panic-log=" + panicLog}
	if !reflect.DeepEqual(configured, want) {
		t.Fatalf("diagnostic arguments=%q, want %q", configured, want)
	}
	started := time.Now()
	contents := "unrelated runtime text\n" +
		"ttc ring0 bridge error: status=0xfae94003 phase=0x100\n" +
		"ttc hvf application error: owner continuation publication raced host return\n"
	if err := os.WriteFile(panicLog, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	if got, want := b.runtimeDiagnosticSince("container-id", started), "ttc hvf application error: owner continuation publication raced host return"; got != want {
		t.Fatalf("runtime diagnostic=%q, want %q", got, want)
	}
	if got := b.runtimeDiagnosticSince("missing", started); got != "" {
		t.Fatalf("missing runtime diagnostic=%q, want empty", got)
	}
}

func TestRuntimeBackendUsesRunscCLI(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	if [ -e "$0.deleted" ]; then
		echo '[]'
		exit 0
	fi
	if [ -e "$0.stopped" ]; then
		echo '[{"id":"web","pid":0,"status":"stopped"}]'
	else
		echo '[{"id":"web","pid":4321,"status":"running"}]'
	fi
	exit 0
fi
if [ "$3" = "delete" ] && [ "$4" = "--force" ] && [ "$5" = "web" ]; then
	touch "$0.deleted"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	if [ -e "$0.stopped" ]; then
		exit 128
	fi
	if [ -e "$0.child" ]; then
		echo '[{"ID":"main","ParentID":"","FilesystemBranch":"main","State":"running","ForkMetrics":{"SourceDowntime":0,"Kernel":{"Total":0},"Total":0}},{"ID":"child","ParentID":"main","FilesystemBranch":"child","State":"paused","ForkMetrics":{"SourceDowntime":1000000,"Kernel":{"Total":2000000},"Total":3000000}}]'
	else
		echo '[{"ID":"main","ParentID":"","State":"running","ForkMetrics":{"SourceDowntime":0,"Kernel":{"Total":0},"Total":0}}]'
	fi
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "--source" ] && [ "$5" = "main" ] && [ "$6" = "--wipe-on-fork" ] && [ "$7" = "--paused" ] && [ "$8" = "web" ] && [ "$9" = "fork" ] && [ "${10}" = "child" ]; then
	touch "$0.child"
	echo '{"ID":"child","ParentID":"main","FilesystemBranch":"child","State":"paused","ForkMetrics":{"SourceDowntime":1000000,"Kernel":{"Total":2000000},"Total":3000000}}'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "exec-list" ] && [ "$6" = "child" ]; then
	echo '[]'
	exit 0
fi

if [ "$3" = "timetravel" ] && [ "$4" = "--console-socket" ] && [ "$6" = "--console-lock" ] && [ "$8" = "--console-ready-fd" ] && [ "$9" = "3" ] && [ "${10}" = "web" ] && [ "${11}" = "console-follow-family" ]; then
	exec env ` + fakeFollowerSocketEnv + `="$5" ` + fakeFollowerMarkerEnv + `="$0.retention" "` + testBinary(t) + `"
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "ps" ] && [ "$6" = "main" ]; then
	echo '[{"uid":0,"pid":1,"ppid":0,"pgid":1,"threads":[1],"c":0,"tty":"?","stime":"12:00","time":"1ms","cmd":"init"}]'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "ps" ] && [ "$6" = "child" ]; then
	echo '[{"uid":1000,"pid":7,"ppid":1,"pgid":7,"threads":[7,8],"c":3,"tty":"?","stime":"12:34","time":"9ms","cmd":"worker"}]'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "size" ] && [ "$6" = "child" ]; then
	echo '{"writable_bytes":32768}'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "--path" ] && { [ "$5" = "/cache" ] || [ "$5" = "/cache-ro" ]; } && [ "$6" = "web" ] && [ "$7" = "filesystem-size" ] && [ "$8" = "child" ]; then
	echo '{"writable_bytes":12288}'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "--path" ] && [ "$5" = "/cache" ] && [ "$6" = "--output" ] && [ "$8" = "web" ] && [ "$9" = "filesystem-tar" ] && [ "${10}" = "child" ]; then
	printf fake-tar >"$7"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "--signal" ] && [ "$5" = "15" ] && [ "$6" = "web" ] && [ "$7" = "signal" ] && [ "$8" = "child" ]; then
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "wait" ] && [ "$6" = "child" ]; then
	echo '{"wait_status":15}'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "wait" ] && [ "$6" = "main" ]; then
	exit 128
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		Name: "web", BundleDir: bundleDir, ImageSize: 2217006,
		ConsoleLogMaxBytes: 4096, ConsoleLogMaxFiles: 3, State: "running", CreatedAt: time.Now(),
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}},
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}
	consoleDir := filepath.Join(containerDir, "console")
	if err := os.MkdirAll(consoleDir, 0700); err != nil {
		t.Fatalf("creating console directory: %v", err)
	}
	retentionData := []byte(`{"evicted_bytes":1234,"evicted_generations":2,"updated_at":"2026-07-17T00:00:00Z"}`)
	if err := os.WriteFile(ttcconsole.RetentionStatsPath(filepath.Join(consoleDir, "main.log")), retentionData, 0600); err != nil {
		t.Fatalf("writing retention stats: %v", err)
	}
	staleRotatedLog := filepath.Join(consoleDir, "child.log"+ttcconsole.RotatedSuffix)
	if err := os.WriteFile(staleRotatedLog, []byte("stale"), 0600); err != nil {
		t.Fatalf("writing stale rotated log: %v", err)
	}
	staleOlderLog := ttcconsole.GenerationPath(filepath.Join(consoleDir, "child.log"), 2)
	if err := os.WriteFile(staleOlderLog, []byte("older"), 0600); err != nil {
		t.Fatalf("writing older stale log: %v", err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatalf("listFamilies: %v", err)
	}
	if len(families) != 1 || families[0].ID != "web" || families[0].ImageSize != 2217006 || len(families[0].Branches) != 1 || families[0].Branches[0].ID != "main" {
		t.Fatalf("listFamilies returned %+v", families)
	}
	if got, err := b.rootfsSize(selector{container: "web", branch: "child"}); err != nil || got != 32768 {
		t.Fatalf("rootfsSize(child)=(%d, %v), want (32768, nil)", got, err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte(`{"root":{"readonly":true}}`), 0600); err != nil {
		t.Fatalf("writing read-only config: %v", err)
	}
	if got, err := b.rootfsSize(selector{container: "web", branch: "main"}); err != nil || got != 0 {
		t.Fatalf("rootfsSize(read-only main)=(%d, %v), want (0, nil)", got, err)
	}
	inspected, err := b.inspect("web")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inspected.State.Status != "running" || inspected.State.Pid != 4321 || len(inspected.TTC.Branches) != 1 || len(inspected.TTC.Branches[0].Processes) != 1 || inspected.TTC.Branches[0].Processes[0].PID != 1 || inspected.TTC.Branches[0].OutputRetention == nil || inspected.TTC.Branches[0].OutputRetention.EvictedBytes != 1234 {
		t.Errorf("runtime-enriched inspect=%+v", inspected)
	}
	child, err := b.fork(selector{container: "web", branch: "main"}, "child", true)
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	if child.ID != "child" || child.ParentID != "main" || child.State != "paused" || child.ForkTotalNS != 3_000_000 || child.KernelForkNS != 2_000_000 {
		t.Errorf("fork returned %+v", child)
	}
	if _, err := os.Stat(filepath.Join(containerDir, "console", "child.log")); err != nil {
		t.Errorf("fork console log: %v", err)
	}
	if _, err := os.Stat(staleRotatedLog); !os.IsNotExist(err) {
		t.Errorf("stale rotated log still exists: %v", err)
	}
	if _, err := os.Stat(staleOlderLog); !os.IsNotExist(err) {
		t.Errorf("older stale log still exists: %v", err)
	}
	if err := b.destroy(selector{container: "web", branch: "child"}, false); err == nil || !strings.Contains(err.Error(), "use -f to force removal") {
		t.Fatalf("unforced paused-branch removal error=%v, want force diagnostic", err)
	}
	marker := runsc + ".retention"
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("console sidecar did not receive persisted retention flags")
		}
		time.Sleep(time.Millisecond)
	}

	processes, err := b.processes(selector{container: "web", branch: "child"})
	if err != nil {
		t.Fatalf("processes: %v", err)
	}
	if len(processes) != 1 || processes[0].PID != 7 || processes[0].UID != 1000 || processes[0].Cmd != "worker" {
		t.Errorf("processes returned %+v", processes)
	}
	if err := b.signal(selector{container: "web", branch: "child"}, 15, false); err != nil {
		t.Fatalf("signal: %v", err)
	}
	status, err := b.wait(selector{container: "web", branch: "child"})
	if err != nil || status != 15 {
		t.Errorf("wait returned (%d, %v), want (15, nil)", status, err)
	}
	store := ttcbundle.Store{Root: dataRoot}
	mainConsole, err := store.BranchConsolePaths("web", "main")
	if err != nil {
		t.Fatalf("BranchConsolePaths(main): %v", err)
	}
	if err := os.WriteFile(mainConsole.WaitStatus, []byte("9\n"), 0600); err != nil {
		t.Fatalf("writing persistent main wait status: %v", err)
	}
	status, err = b.wait(selector{container: "web", branch: "main"})
	if err != nil || status != 9 {
		t.Errorf("wait fallback returned (%d, %v), want (9, nil)", status, err)
	}
	persisted, err := store.LoadContainer("web")
	if err != nil {
		t.Fatalf("LoadContainer after main wait: %v", err)
	}
	if persisted.State != "exited" || persisted.ExitStatus == nil || *persisted.ExitStatus != 137 || persisted.ExitedAt == nil {
		t.Errorf("main wait did not reconcile persistent state: %+v", persisted)
	}
	if err := b.destroy(selector{container: "web", branch: "child"}, true); err == nil {
		t.Error("destroy swallowed a live-sandbox control error")
	}
	if err := os.WriteFile(runsc+".stopped", nil, 0600); err != nil {
		t.Fatalf("marking fake sandbox stopped: %v", err)
	}
	families, err = b.listFamilies()
	if err != nil {
		t.Fatalf("listFamilies after runtime stopped: %v", err)
	}
	mainState := ""
	if len(families) == 1 {
		for _, branch := range families[0].Branches {
			if branch.ID == "main" {
				mainState = branch.State
			}
		}
	}
	if len(families) != 1 || families[0].State != "exited" || mainState != "exited" {
		t.Fatalf("stopped runtime leaked through TTC state: %+v", families)
	}
	if err := b.destroy(selector{container: "web", branch: "child"}, true); err != nil {
		t.Errorf("destroy after sandbox exit: %v", err)
	}
	if err := b.destroy(selector{container: "missing", branch: "child"}, true); err == nil {
		t.Error("destroy accepted a nonexistent persistent container")
	}
}

func TestRuntimeBackendResolvesStableContainerID(t *testing.T) {
	dir := t.TempDir()
	id := "1234567890ab" + strings.Repeat("c", 52)
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
id="` + id + `"
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
shift 2
case "$1 $2 $3 $4" in
"list --format=json --sandbox ")
	printf "[{\"id\":\"%s\",\"pid\":2468,\"status\":\"running\"}]\n" "$id"
	;;
"timetravel $id branches ")
	echo "[{\"ID\":\"main\",\"ParentID\":\"\",\"State\":\"running\",\"ForkMetrics\":{\"SourceDowntime\":0,\"Kernel\":{\"Total\":0},\"Total\":0}}]"
	;;
"timetravel $id ps main")
	echo "[{\"uid\":0,\"pid\":1,\"ppid\":0,\"pgid\":1,\"threads\":[1],\"c\":0,\"tty\":\"?\",\"stime\":\"12:00\",\"time\":\"1ms\",\"cmd\":\"init\"}]"
	;;
"timetravel $id pause main"|"timetravel $id resume main")
	;;
"delete --force $id ")
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", id)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: id, Name: "web", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}

	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatalf("listFamilies: %v", err)
	}
	if len(families) != 1 || families[0].ID != id || families[0].Name != "web" || families[0].SandboxPID != 2468 {
		t.Fatalf("stable family=%+v", families)
	}
	for _, identifier := range []string{"web", id[:16]} {
		info, err := b.inspect(identifier)
		if err != nil {
			t.Fatalf("inspect(%q): %v", identifier, err)
		}
		if info.ID != id || info.Name != "/web" || len(info.TTC.Branches) != 1 || len(info.TTC.Branches[0].Processes) != 1 {
			t.Errorf("inspect(%q)=%+v", identifier, info)
		}
	}
	target := selector{container: "web", branch: "main"}
	if err := b.pause(target); err != nil {
		t.Fatalf("pause by name: %v", err)
	}
	if err := b.resume(selector{container: id[:16], branch: "main"}); err != nil {
		t.Fatalf("resume by ID prefix: %v", err)
	}
	if err := b.remove("web", true, false); err != nil {
		t.Fatalf("remove by name: %v", err)
	}
	if _, err := os.Stat(containerDir); !os.IsNotExist(err) {
		t.Errorf("removed ID-keyed state still exists: %v", err)
	}
}

func TestRuntimeBackendExecUsesBranchFlag(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" = "--root" ] && [ "$2" = "/runtime" ] &&
   [ "$3" = "exec" ] && [ "$4" = "--ttc-allow-stopped-sandbox" ] &&
   [ "$5" = "--branch" ] && [ "$6" = "child" ] &&
   [ "$7" = "--exec-id" ] && [ "$8" = "exec-test" ] &&
   [ "$9" = "--internal-console" ] && [ "${10}" = "ttc-exec-test" ] &&
   [ "${11}" = "--env" ] && [ "${12}" = "A=1" ] &&
   [ "${13}" = "--cwd" ] && [ "${14}" = "/work" ] &&
   [ "${15}" = "--resolve-user" ] && [ "${16}" = "123:456" ] &&
   [ "${17}" = "--additional-gids" ] && [ "${18}" = "12" ] &&
   [ "${19}" = "--additional-gids" ] && [ "${20}" = "34" ] &&
   [ "${21}" = "--cap" ] && [ "${22}" = "CAP_CHOWN" ] &&
   [ "${23}" = "--cap" ] && [ "${24}" = "CAP_SYS_PTRACE" ] &&
   [ "${25}" = "web" ] && [ "${26}" = "echo" ] && [ "${27}" = "ok" ]; then
	echo branch-output
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	var stdout, stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, stdout: &stdout, stderr: &stderr}
	status, err := b.exec(execRequest{
		target:         selector{container: "web", branch: "child"},
		execID:         "exec-test",
		args:           []string{"echo", "ok"},
		env:            []string{"A=1"},
		cwd:            "/work",
		user:           "123:456",
		additionalGIDs: []string{"12", "34"},
		capabilities:   []string{"CAP_CHOWN", "CAP_SYS_PTRACE"},
	})
	if err != nil || status != 0 {
		t.Fatalf("exec returned status=%d err=%v stderr=%q", status, err, stderr.String())
	}
	if stdout.String() != "branch-output\n" {
		t.Errorf("stdout=%q", stdout.String())
	}
}

// An exec that a removal of its branch raced, which took the branch from its
// runtime before the exec's process ran there, failed with runsc's words and
// 128, "executing processes for container: ... branch "x" does not exist". It
// is refused as an exec of a branch that does not exist, which it names as
// given, whether the removal took the branch's record or the family's, as is
// one whose branch is gone from the family's record when the exec reads it,
// which named the branch alone, `branch "x" does not exist`. An exec whose
// branch is there reports its failure as before.
func TestExecRacingItsBranchRemoval(t *testing.T) {
	for _, removal := range []string{"branch", "family", ""} {
		t.Run("removed="+removal, func(t *testing.T) {
			dataRoot := t.TempDir()
			const id = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
			containerDir := filepath.Join(dataRoot, "containers", id)
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			info := ttcbundle.ContainerInfo{
				ID: id, Name: "demo", BundleDir: bundleDir, State: "running",
				Branches: []ttcbundle.BranchInfo{
					{ID: defaultBranchID, State: "running", StorageState: "local"},
					{ID: "x", ParentID: defaultBranchID, State: "running", StorageState: "local"},
				},
			}
			record := filepath.Join(containerDir, "container.json")
			if err := writeCurrentBundleFixture(record, info); err != nil {
				t.Fatal(err)
			}
			// The exec runs where its family's runtime is; here, the runtime
			// fails it, and the removal, if any, comes first.
			failure := errors.New(`executing processes for container: executing command "cat /lineage" in sandbox: branch "x" does not exist`)
			previous := embeddedExecFailure
			t.Cleanup(func() { embeddedExecFailure = previous })
			embeddedExecFailure = func([]string, []string, bool, io.Reader, io.Writer, io.Writer, *os.File) (int, error) {
				switch removal {
				case "branch":
					info.Branches = info.Branches[:1]
					if err := writeCurrentBundleFixture(record, info); err != nil {
						t.Error(err)
					}
				case "family":
					if err := os.RemoveAll(containerDir); err != nil {
						t.Error(err)
					}
				}
				return 127, failure
			}
			var stderr bytes.Buffer
			b := &runtimeBackend{root: filepath.Join(dataRoot, "runsc-root"), runsc: filepath.Join(t.TempDir(), "ttcd"), dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: &stderr}
			status, err := b.exec(execRequest{target: selector{container: "demo", branch: "x"}, args: []string{"cat", "/lineage"}})
			if removal == "" {
				if status != 127 || err != nil || stderr.String() != failure.Error()+"\n" {
					t.Errorf("exec of a branch there: status=%d err=%v stderr=%q, want 127 and the runtime's failure", status, err, stderr.String())
				}
				return
			}
			if status != 1 || err == nil || err.Error() != "branch demo@x does not exist" || stderr.Len() != 0 {
				t.Errorf("exec of a branch removed under it: status=%d err=%v stderr=%q, want 1 and that demo@x does not exist", status, err, stderr.String())
			}
			if removal != "branch" {
				return
			}
			// Removed before the exec reads the record, the branch is refused
			// before the runtime is asked.
			embeddedExecFailure = func([]string, []string, bool, io.Reader, io.Writer, io.Writer, *os.File) (int, error) {
				t.Error("the runtime ran an exec of a branch removed before it")
				return 0, nil
			}
			status, err = b.exec(execRequest{target: selector{container: "demo", branch: "x"}, args: []string{"true"}})
			if status != 1 || err == nil || err.Error() != "branch demo@x does not exist" || stderr.Len() != 0 {
				t.Errorf("exec of a branch removed before it: status=%d err=%v stderr=%q, want 1 and that demo@x does not exist", status, err, stderr.String())
			}
		})
	}
}

// An exec that met its branch half removed, taken from its runtime by a
// removal that had yet to take it from the runtime's record, failed with
// runsc's words and 128, as the removal takes no lock an exec takes. It waits
// the removal out and is refused as an exec of a branch that does not exist,
// and reports its failure as before if the removal ended without taking the
// branch, or its client left first. It waits for no removal of its own.
func TestExecWaitsOutTheRemovalOfItsBranch(t *testing.T) {
	for _, tc := range []string{"removed", "kept", "own", "client-gone"} {
		t.Run(tc, func(t *testing.T) {
			dataRoot := t.TempDir()
			const id = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
			containerDir := filepath.Join(dataRoot, "containers", id)
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			info := ttcbundle.ContainerInfo{
				ID: id, Name: "demo", BundleDir: bundleDir, State: "running",
				Branches: []ttcbundle.BranchInfo{
					{ID: defaultBranchID, State: "running", StorageState: "local"},
					{ID: "x", ParentID: defaultBranchID, State: "running", StorageState: "local"},
				},
			}
			record := filepath.Join(containerDir, "container.json")
			if err := writeCurrentBundleFixture(record, info); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			operations := &familyOperations{}
			gone := make(chan struct{})
			b := &runtimeBackend{root: filepath.Join(dataRoot, "runsc-root"), runsc: filepath.Join(t.TempDir(), "ttcd"), dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: &stderr, operations: operations, clientGone: gone}
			remover := &runtimeBackend{}
			if tc == "own" {
				remover = b
			}
			removing := operations.beginRemoving(id, "x", remover)
			t.Cleanup(removing)
			// The removal goes on as the exec fails: it takes the branch from
			// the record, unless it fails, and ends.
			var ended atomic.Bool
			failure := errors.New(`executing processes for container: executing command "cat /lineage" in sandbox: branch "x" does not exist`)
			previous := embeddedExecFailure
			t.Cleanup(func() { embeddedExecFailure = previous })
			embeddedExecFailure = func([]string, []string, bool, io.Reader, io.Writer, io.Writer, *os.File) (int, error) {
				go func() {
					time.Sleep(200 * time.Millisecond)
					switch tc {
					case "removed":
						removedInfo := info
						removedInfo.Branches = info.Branches[:1]
						if err := writeCurrentBundleFixture(record, removedInfo); err != nil {
							t.Error(err)
						}
					case "client-gone":
						close(gone)
						return
					case "own":
						return
					}
					ended.Store(true)
					removing()
				}()
				return 127, failure
			}
			type result struct {
				status int
				err    error
			}
			results := make(chan result, 1)
			go func() {
				status, err := b.exec(execRequest{target: selector{container: "demo", branch: "x"}, args: []string{"cat", "/lineage"}})
				results <- result{status, err}
			}()
			var r result
			select {
			case r = <-results:
			case <-time.After(10 * time.Second):
				t.Fatal("the exec waited for a removal that did not end")
			}
			if tc == "removed" {
				if r.status != 1 || r.err == nil || r.err.Error() != "branch demo@x does not exist" || stderr.Len() != 0 {
					t.Errorf("exec of a branch removed under it: status=%d err=%v stderr=%q, want 1 and that demo@x does not exist", r.status, r.err, stderr.String())
				}
				return
			}
			if r.status != 127 || r.err != nil || stderr.String() != failure.Error()+"\n" {
				t.Errorf("exec of a branch there: status=%d err=%v stderr=%q, want 127 and the runtime's failure", r.status, r.err, stderr.String())
			}
			if tc == "kept" && !ended.Load() {
				t.Error("the exec answered before the removal of its branch ended")
			}
		})
	}
}

// A top, a diff, a wait or a logs that meets its branch half removed, by a
// removal that takes no lock any of them takes, failed in the runtime's words,
// or, the logs, the removal's refusal of new console clients. Each waits the
// removal out and is refused as a command on a branch that does not exist,
// and fails as before if the removal ended without taking the branch. A wait
// whose branch's removal took the runtime's record, as one of the runtime's
// last branch does, before the wait read its persistent status, is refused
// alike.
func TestReadCommandsWaitOutTheRemovalOfTheirBranch(t *testing.T) {
	for _, command := range []string{"top", "diff", "wait", "logs", "wait-whole"} {
		for _, removed := range []bool{true, false} {
			if command == "wait-whole" && !removed {
				continue
			}
			t.Run(fmt.Sprintf("%s/removed=%t", command, removed), func(t *testing.T) {
				dataRoot := t.TempDir()
				const id = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
				containerDir := filepath.Join(dataRoot, "containers", id)
				bundleDir := filepath.Join(containerDir, "bundle")
				if err := os.MkdirAll(bundleDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				info := ttcbundle.ContainerInfo{
					ID: id, Name: "demo", BundleDir: bundleDir, State: "running",
					Branches: []ttcbundle.BranchInfo{
						{ID: defaultBranchID, State: "running", StorageState: "local"},
						{ID: "x", ParentID: defaultBranchID, State: "running", StorageState: "local"},
					},
				}
				record := filepath.Join(containerDir, "container.json")
				if err := writeCurrentBundleFixture(record, info); err != nil {
					t.Fatal(err)
				}
				// The runtime runs the family, and fails each command on x as a
				// removal destroying x does; with wait-whole, the removal, of
				// the runtime's last branch, takes the runtime's record too.
				runsc := filepath.Join(t.TempDir(), "runsc")
				takes := ""
				if command == "wait-whole" {
					takes = "mv '" + containerDir + "' '" + filepath.Join(dataRoot, "gone") + "'; "
				}
				script := `#!/bin/sh
for arg; do
	case $arg in
	list) printf '[{"id":"` + id + `","pid":%s,"status":"running"}]\n' "$PPID"; exit 0;;
	ps|wait|filesystem-publish) ` + takes + `echo "$arg in live branch \"x\": branch \"x\" is destroying" >&2; exit 1;;
	esac
done
echo "unexpected command: $*" >&2
exit 2
`
				if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
				server := &daemonServer{}
				b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, operations: &familyOperations{}, consoleSidecars: server, cancelClient: func() {}}
				// The removal has destroyed x in the runtime, and detached its
				// console clients; it takes x from the record, unless it fails,
				// and ends.
				removing := b.operations.beginRemoving(id, "x", &runtimeBackend{})
				t.Cleanup(removing)
				releaseClients, err := server.QuiesceConsoleClients(selector{container: id, branch: "x"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(releaseClients)
				go func() {
					time.Sleep(200 * time.Millisecond)
					if removed && command != "wait-whole" {
						removedInfo := info
						removedInfo.Branches = info.Branches[:1]
						if err := writeCurrentBundleFixture(record, removedInfo); err != nil {
							t.Error(err)
						}
					}
					removing()
				}()
				target := selector{container: "demo", branch: "x"}
				var want string
				done := make(chan error, 1)
				go func() {
					var err error
					switch command {
					case "top":
						_, err = b.processes(target)
						want = "is destroying"
					case "diff":
						_, err = b.diff(target)
						want = "is destroying"
					case "wait", "wait-whole":
						_, err = b.wait(target)
						want = "is destroying"
					case "logs":
						err = b.logs(target, logsOptions{Tail: -1})
						want = "are being detached"
					}
					done <- err
				}()
				select {
				case err = <-done:
				case <-time.After(10 * time.Second):
					t.Fatalf("%s waited for a removal that did not end", command)
				}
				if removed {
					if err == nil || err.Error() != "branch demo@x does not exist" {
						t.Errorf("%s of a branch removed under it: %v, want that demo@x does not exist", command, err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s of a branch there: %v, want the failure as before, %q", command, err, want)
				}
			})
		}
	}
}

// A stats of a branch that its runtime's record lacks as it resolves it, as a
// removal of its family took the branch from the record, or the record, is
// refused as a command on a branch that does not exist, not in the record's
// words.
func TestStatsOfABranchItsRecordLacks(t *testing.T) {
	dataRoot := t.TempDir()
	const id = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
	containerDir := filepath.Join(dataRoot, "containers", id)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: id, Name: "demo", BundleDir: bundleDir, State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, State: "running", StorageState: "local"}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
for arg; do
	case $arg in
	list) printf '[{"id":"` + id + `","pid":%s,"status":"running"}]\n' "$PPID"; exit 0;;
	esac
done
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, operations: &familyOperations{}}
	_, err := b.resourceStats(selector{container: "demo", branch: "x"})
	if err == nil || err.Error() != "branch demo@x does not exist" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resourceStats(demo@x) = %v, want it refused as a branch that does not exist", err)
	}
}

// A stats that meets a branch of its family half removed, by a removal that
// takes no lock a stats takes, failed in the runtime's words. It waits the
// removal out and accounts the branches it left, or, if the removal took the
// stats' own branch, is refused as a command on a branch that does not exist;
// and it fails as before if the removal ended without taking the branch.
func TestStatsAccountsTheBranchesARemovalLeaves(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		// removed has the removal take x from the record.
		removed bool
		// want is the stats' failure; "" has it account main alone.
		want string
	}{
		{name: "sibling", target: defaultBranchID, removed: true},
		{name: "own", target: "x", removed: true, want: "branch demo@x does not exist"},
		{name: "kept", target: defaultBranchID, want: `branch "x" is destroying`},
		{name: "own-kept", target: "x", want: `branch "x" is destroying`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataRoot := t.TempDir()
			const id = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
			containerDir := filepath.Join(dataRoot, "containers", id)
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			info := ttcbundle.ContainerInfo{
				ID: id, Name: "demo", BundleDir: bundleDir, State: "running",
				Branches: []ttcbundle.BranchInfo{
					{ID: defaultBranchID, State: "running", StorageState: "local"},
					{ID: "x", ParentID: defaultBranchID, State: "running", StorageState: "local"},
				},
			}
			record := filepath.Join(containerDir, "container.json")
			if err := writeCurrentBundleFixture(record, info); err != nil {
				t.Fatal(err)
			}
			// The runtime runs the family, and fails each publication of
			// x's metadata as a removal destroying x does.
			runsc := filepath.Join(t.TempDir(), "runsc")
			script := `#!/bin/sh
for arg; do
	case $arg in
	list) printf '[{"id":"` + id + `","pid":%s,"status":"running"}]\n' "$PPID"; exit 0;;
	filesystem-publish)
		case " $* " in
		*" x "*) echo 'publishing filesystem metadata for branches: branch "x" is destroying' >&2; exit 1;;
		esac
		exit 0;;
	stats) echo '{"branches":[{"id":"main","state":"running","private_bytes":4096,"total_bytes":4096}],"unique_bytes":4096}'; exit 0;;
	esac
done
echo "unexpected command: $*" >&2
exit 2
`
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, operations: &familyOperations{}}
			// Another request's removal has destroyed x in the runtime; it
			// takes x from the record, unless it fails, and ends.
			removing := b.operations.beginRemoving(id, "x", &runtimeBackend{})
			t.Cleanup(removing)
			go func() {
				time.Sleep(200 * time.Millisecond)
				if tc.removed {
					removedInfo := info
					removedInfo.Branches = info.Branches[:1]
					if err := writeCurrentBundleFixture(record, removedInfo); err != nil {
						t.Error(err)
					}
				}
				removing()
			}()
			type answer struct {
				stats FamilyResourceStats
				err   error
			}
			done := make(chan answer, 1)
			go func() {
				stats, err := b.resourceStats(selector{container: "demo", branch: tc.target})
				done <- answer{stats, err}
			}()
			var got answer
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the stats waited for a removal that did not end")
			}
			if tc.want != "" {
				if got.err == nil || !strings.Contains(got.err.Error(), tc.want) {
					t.Fatalf("stats of demo@%s: %v, want %q", tc.target, got.err, tc.want)
				}
				if tc.removed && got.err.Error() != tc.want {
					t.Errorf("stats of demo@%s: %v, want only %q", tc.target, got.err, tc.want)
				}
				return
			}
			if got.err != nil {
				t.Fatalf("stats of demo@%s: %v, want the branches the removal left accounted", tc.target, got.err)
			}
			var targets []string
			for _, branch := range got.stats.Branches {
				targets = append(targets, branch.Target)
			}
			if !slices.Equal(targets, []string{"demo@main"}) || got.stats.ResidentMemoryUniqueBytes != 4096 {
				t.Errorf("stats of demo@%s accounted %q, %d resident bytes, want demo@main alone, 4096", tc.target, targets, got.stats.ResidentMemoryUniqueBytes)
			}
		})
	}
}

// A stats of a branch of a remote fork's runtime that meets a sibling whose
// fork a removal canceled, which takes the runtime's sibling without the
// family's lock and removes its placement next, accounts the branches the
// removal leaves, though the sibling is placed and recorded still.
func TestStatsLeavesOutABranchWhoseForkARemovalCanceled(t *testing.T) {
	const (
		family = "family"
		fork   = "fork-0123456789abcdef0123456789abcdef"
	)
	root := t.TempDir()
	writeContainer := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", info.ID)
		info.BundleDir = filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	created := time.Unix(1, 0).UTC()
	writeContainer(ttcbundle.ContainerInfo{
		ID: family, Name: "web", State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", StorageState: "local", CreatedAt: created}},
	})
	writeContainer(ttcbundle.ContainerInfo{
		ID: fork, Name: fork, State: "running", DistributedFamilyID: family, DistributedForkTransactionID: fork,
		Branches: []ttcbundle.BranchInfo{
			{ID: "x", ParentID: "main", State: "running", StorageState: "local", CreatedAt: created},
			{ID: "y", ParentID: "x", State: "running", StorageState: "local", CreatedAt: created},
		},
	})
	store, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"x", "y"} {
		if _, err := store.Create(cluster.PlacementRecord{
			FamilyID: family, FamilyName: "web", BranchID: branch, OwnerNode: "node-b", OwnerIncarnation: "boot-b",
			PhysicalContainer: fork, PhysicalBranch: branch, State: cluster.PlacementRunning,
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{
		fork: {
			Identity: cluster.ForkIdentity{
				TransactionID: fork, SourceNodeID: "node-a", TargetNodeID: "node-b",
				SourceContainer: family, SourceBranch: "main", TargetContainer: family, TargetBranch: "x", TargetVisibleBranch: "x",
			},
			State: cluster.TransactionCanceled, Revision: 9,
		},
	}}
	// The runtime fails each publication of x's metadata, as the cancel's
	// teardown of x does.
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
for arg; do
	case $arg in
	filesystem-publish)
		case " $* " in
		*" x "*) echo 'publishing filesystem metadata for branches: no control socket found for sandbox' >&2; exit 1;;
		esac
		exit 0;;
	stats) echo '{"branches":[{"id":"y","state":"running","private_bytes":4096,"total_bytes":4096}],"unique_bytes":4096}'; exit 0;;
	esac
done
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-b",
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, operations: &familyOperations{},
		distributedSource: &distributedSourceRuntime{placements: store, transactions: transactions},
	}
	stats, err := b.resourceStats(selector{container: "web", branch: "y"})
	if err != nil {
		t.Fatalf("stats of web@y: %v, want the branches the removal leaves accounted", err)
	}
	// The node names the branches by its runtime, which the cluster's
	// entry names by the family.
	var branches []string
	for _, branch := range stats.Branches {
		_, id, _ := strings.Cut(branch.Target, "@")
		branches = append(branches, id)
	}
	if !slices.Equal(branches, []string{"y"}) || stats.ResidentMemoryUniqueBytes != 4096 {
		t.Errorf("stats of web@y accounted branches %q, %d resident bytes, want y alone, 4096", branches, stats.ResidentMemoryUniqueBytes)
	}
}

// A pause, a resume or an exec of a branch that a remote fork placed in a
// runtime of its own, or a top, a diff, a wait, a logs or a stats, which a
// removal of the branch takes as the command runs, is refused as one of a
// branch that does not exist. The removal cancels the fork, which takes the
// runtime, and then removes the branch's placement: the runtime's teardown
// fails the command, or the command finds the runtime's record gone, or the
// teardown takes the record as the command records what it did. A branch whose
// record or placement goes so, its fork not canceled, is refused alike, as is
// one that a removal on the node is taking, which the command waits out; one
// whose fork goes on, or that the cancel of another branch's fork does not
// take, fails as before.
func TestCommandRacingTheCancelOfItsFork(t *testing.T) {
	const (
		family = "family"
		fork   = "fork-0123456789abcdef0123456789abcdef"
		other  = "fork-fedcba9876543210fedcba9876543210"
	)
	const gone = "branch web@x does not exist"
	for _, tc := range []struct {
		name, verb string
		// canceled is the branch whose fork a removal canceled, if any.
		canceled string
		// runtime is what the runtime does with the command: "fails" it, as
		// the teardown does, or "succeeds", the teardown taking the runtime's
		// record after; "" has the teardown take the record before.
		runtime string
		// unplaced has the branch's placement go once the command resolved
		// the branch.
		unplaced bool
		// branchless has the runtime's record without the branch, as the
		// cancel of a fork into a runtime the family had leaves it.
		branchless bool
		// removing has a removal of the branch under way on the node as the
		// command runs, which takes the branch's placement and ends.
		removing bool
		want     string
	}{
		{name: "torn-down", verb: "pause", canceled: "x", runtime: "fails", want: gone},
		{name: "torn-down-resume", verb: "resume", canceled: "x", runtime: "fails", want: gone},
		{name: "after", verb: "pause", canceled: "x", want: gone},
		{name: "recording", verb: "pause", canceled: "x", runtime: "succeeds", want: gone},
		{name: "recording-resume", verb: "resume", canceled: "x", runtime: "succeeds", want: gone},
		{name: "recording-uncanceled", verb: "pause", runtime: "succeeds", want: gone},
		{name: "unplaced", verb: "pause", runtime: "fails", unplaced: true, want: gone},
		{name: "exec", verb: "exec", canceled: "x", runtime: "fails", want: gone},
		{name: "live", verb: "pause", runtime: "fails", want: "no control socket"},
		{name: "other-canceled", verb: "pause", canceled: "y", runtime: "fails", want: "no control socket"},
		{name: "exec-live", verb: "exec", runtime: "fails", want: "no control socket"},
		{name: "branchless", verb: "pause", canceled: "x", branchless: true, want: gone},
		{name: "live-after", verb: "pause", want: "loading physical runtime for web@x: "},
		{name: "branchless-live", verb: "pause", branchless: true, want: "loading physical runtime branch for web@x: "},
		{name: "removing", verb: "pause", runtime: "fails", removing: true, want: gone},
		{name: "removing-resume", verb: "resume", runtime: "fails", removing: true, want: gone},
		{name: "removing-exec", verb: "exec", runtime: "fails", removing: true, want: gone},
		{name: "removing-after", verb: "pause", removing: true, want: gone},
		{name: "removing-branchless", verb: "pause", branchless: true, removing: true, want: gone},
		{name: "top", verb: "top", canceled: "x", runtime: "fails", want: gone},
		{name: "diff", verb: "diff", canceled: "x", runtime: "fails", want: gone},
		{name: "wait", verb: "wait", canceled: "x", runtime: "fails", want: gone},
		{name: "logs", verb: "logs", canceled: "x", runtime: "fails", want: gone},
		{name: "top-live", verb: "top", runtime: "fails", want: "no control socket"},
		{name: "wait-live", verb: "wait", runtime: "fails", want: "no control socket"},
		{name: "stats", verb: "stats", canceled: "x", runtime: "fails", want: gone},
		{name: "stats-after", verb: "stats", canceled: "x", want: gone},
		{name: "stats-removing", verb: "stats", runtime: "fails", removing: true, want: gone},
		{name: "stats-live", verb: "stats", runtime: "fails", want: "no control socket"},
		{name: "stats-other-canceled", verb: "stats", canceled: "y", runtime: "fails", want: "no control socket"},
		{name: "stats-recording", verb: "stats", runtime: "succeeds", want: gone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeContainer := func(info ttcbundle.ContainerInfo) {
				t.Helper()
				containerDir := filepath.Join(root, "containers", info.ID)
				info.BundleDir = filepath.Join(containerDir, "bundle")
				if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
					t.Fatal(err)
				}
			}
			created := time.Unix(1, 0).UTC()
			writeContainer(ttcbundle.ContainerInfo{
				ID: family, Name: "web", State: "running",
				Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", StorageState: "local", CreatedAt: created}},
			})
			state := "running"
			if tc.verb == "resume" {
				state = "paused"
			}
			recorded := "x"
			if tc.branchless {
				recorded = "z"
			}
			writeContainer(ttcbundle.ContainerInfo{
				ID: fork, Name: fork, State: state, DistributedFamilyID: family, DistributedForkTransactionID: fork,
				Branches: []ttcbundle.BranchInfo{{ID: recorded, ParentID: "main", State: state, StorageState: "local", CreatedAt: created}},
			})
			store, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
			if err != nil {
				t.Fatal(err)
			}
			placementState := cluster.PlacementRunning
			if tc.verb == "resume" {
				placementState = cluster.PlacementPaused
			}
			for branch, physical := range map[string]string{"x": fork, "y": other} {
				if _, err := store.Create(cluster.PlacementRecord{
					FamilyID: family, FamilyName: "web", BranchID: branch, OwnerNode: "node-b", OwnerIncarnation: "boot-b",
					PhysicalContainer: physical, PhysicalBranch: branch, State: placementState,
				}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			placements := &racingPlacements{PlacementCatalog: store}
			if tc.unplaced {
				placements.afterLookup = func() {
					record, err := store.Lookup(family, "x")
					if err != nil {
						t.Error(err)
						return
					}
					if err := store.Remove(family, "x", record.Generation); err != nil {
						t.Error(err)
					}
				}
			}
			// Each branch's fork, which a removal of the branch canceled.
			transactions := &memoryTransactionCatalog{records: make(map[string]cluster.Transaction)}
			for branch, id := range map[string]string{"x": fork, "y": other} {
				state := cluster.TransactionDraining
				if tc.canceled == branch {
					state = cluster.TransactionCanceled
				}
				transactions.records[id] = cluster.Transaction{
					Identity: cluster.ForkIdentity{
						TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b",
						SourceContainer: family, SourceBranch: "main", TargetContainer: family, TargetBranch: branch, TargetVisibleBranch: branch,
					},
					State: state, Revision: 9,
				}
			}
			tornDown := filepath.Join(root, "torn-down")
			script := "#!/bin/sh\necho unexpected >&2\nexit 3\n"
			switch tc.runtime {
			case "fails":
				script = "#!/bin/sh\necho 'pausing live branch \"x\": no control socket found for sandbox \"" + fork + "\"' >&2\nexit 1\n"
			case "succeeds":
				script = "#!/bin/sh\nmv '" + filepath.Join(root, "containers", fork) + "' '" + tornDown + "'\n"
			case "":
				if tc.branchless {
					break
				}
				if err := os.Rename(filepath.Join(root, "containers", fork), tornDown); err != nil {
					t.Fatal(err)
				}
			}
			runsc := filepath.Join(t.TempDir(), "runsc")
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			b := &runtimeBackend{
				root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-b",
				stdin: strings.NewReader(""), stdout: io.Discard, stderr: &stderr, operations: &familyOperations{},
				distributedSource: &distributedSourceRuntime{placements: placements, transactions: transactions},
			}
			if tc.removing {
				removing := b.operations.beginRemoving(fork, "x", &runtimeBackend{})
				t.Cleanup(removing)
				go func() {
					time.Sleep(200 * time.Millisecond)
					defer removing()
					record, err := store.Lookup(family, "x")
					if err != nil {
						t.Error(err)
						return
					}
					if err := store.Remove(family, "x", record.Generation); err != nil {
						t.Error(err)
					}
				}()
			}
			target := selector{container: "web", branch: "x"}
			switch tc.verb {
			case "pause":
				err = b.pause(target)
			case "resume":
				err = b.resume(target)
			case "top":
				_, err = b.processes(target)
			case "diff":
				_, err = b.diff(target)
			case "wait":
				_, err = b.wait(target)
			case "logs":
				err = b.logs(target, logsOptions{Tail: -1})
			case "stats":
				var stats FamilyResourceStats
				stats, err = b.resourceStats(target)
				if err == nil && tc.removing && !slices.ContainsFunc(stats.Branches, func(branch BranchResourceStats) bool {
					return strings.HasSuffix(branch.Target, "@x")
				}) {
					// The removal took the branch's placement before the
					// accounting read the family's placements, as on a
					// loaded host: the node leaves the branch out, and the
					// stats that asked it refuses the branch then (see
					// executeDistributedStats).
					return
				}
			case "exec":
				// The exec's runtime fails it as the teardown does.
				failure := errors.New(`executing processes for container: no control socket found for sandbox "` + fork + `"`)
				previous := embeddedExecFailure
				t.Cleanup(func() { embeddedExecFailure = previous })
				embeddedExecFailure = func([]string, []string, bool, io.Reader, io.Writer, io.Writer, *os.File) (int, error) {
					return 128, failure
				}
				b.runsc = filepath.Join(t.TempDir(), "ttcd")
				var status int
				status, err = b.exec(execRequest{target: target, args: []string{"cat", "/lineage"}})
				if tc.want != gone {
					if status != 128 || err != nil || !strings.Contains(stderr.String(), tc.want) {
						t.Fatalf("exec of a live branch its runtime failed: status=%d err=%v stderr=%q, want 128 and the runtime's failure", status, err, stderr.String())
					}
					return
				}
				if status != 1 {
					t.Errorf("exec of a branch being removed: status=%d, want 1", status)
				}
			}
			if tc.want == gone {
				if err == nil || err.Error() != gone {
					t.Fatalf("%s of a branch being removed: %v, want %q", tc.verb, err, gone)
				}
				return
			}
			if err == nil || err.Error() == gone || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s of a branch not being removed: %v, want the failure as before, %q", tc.verb, err, tc.want)
			}
		})
	}
}

// embeddedExec, which a cp's helper runs through, writes the failure of the
// exec it ran to stderr, if it has one, and returns the exec's status.
func TestEmbeddedExecWritesItsFailure(t *testing.T) {
	failure := errors.New(`executing processes for container: executing command "/helper": permission denied`)
	previous := embeddedExecFailure
	t.Cleanup(func() { embeddedExecFailure = previous })
	embeddedExecFailure = func([]string, []string, bool, io.Reader, io.Writer, io.Writer, *os.File) (int, error) {
		return 126, failure
	}
	var stderr bytes.Buffer
	if status := embeddedExec(nil, nil, false, nil, nil, &stderr, nil); status != 126 || stderr.String() != failure.Error()+"\n" {
		t.Errorf("failed exec: status=%d stderr=%q, want 126 and the failure", status, stderr.String())
	}
	if status := embeddedExec(nil, nil, false, nil, nil, nil, nil); status != 126 {
		t.Errorf("failed exec without stderr: status=%d, want 126", status)
	}
	embeddedExecFailure = func([]string, []string, bool, io.Reader, io.Writer, io.Writer, *os.File) (int, error) {
		return 3, nil
	}
	stderr.Reset()
	if status := embeddedExec(nil, nil, false, nil, nil, &stderr, nil); status != 3 || stderr.Len() != 0 {
		t.Errorf("exec that exited 3: status=%d stderr=%q, want 3 and nothing written", status, stderr.String())
	}
}

func TestExecUserArgs(t *testing.T) {
	for _, tc := range []struct {
		user     string
		groupAdd []string
		want     []string
	}{
		// Without -u, the exec has the container's user and groups, which
		// have its --group-add already.
		{user: "", groupAdd: []string{"wheel"}, want: nil},
		{user: "nobody", want: []string{"--resolve-user", "nobody"}},
		{user: "1234:wheel", groupAdd: []string{"wheel", "4242"}, want: []string{"--resolve-user", "1234:wheel", "--group-add", "wheel", "--group-add", "4242"}},
	} {
		if got := execUserArgs(tc.user, tc.groupAdd); !slices.Equal(got, tc.want) {
			t.Errorf("execUserArgs(%q, %q) = %q, want %q", tc.user, tc.groupAdd, got, tc.want)
		}
	}
}

// A detached exec keeps its input open for an attachment only with -i;
// without it, runsc is not asked to, and the process reads end of file, as
// Docker's reads /dev/null.
func TestRuntimeBackendDetachedExecKeepsInputOnlyWhenInteractive(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	// The fake ends the exec with 42 once it has checked the flags, before
	// the daemon would look for the detached session.
	script := `#!/bin/sh
case " $* " in
  *" --detach "*) ;;
  *) echo "--detach missing: $*" >&2; exit 2 ;;
esac
case " $* " in
  *" --internal-console-stdin "*) [ "$ZZG_WANT_STDIN" = 1 ] && exit 42 ;;
  *) [ "$ZZG_WANT_STDIN" = 0 ] && exit 42 ;;
esac
echo "unexpected input flags: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	for _, interactive := range []bool{false, true} {
		want := "0"
		if interactive {
			want = "1"
		}
		t.Setenv("ZZG_WANT_STDIN", want)
		var stderr bytes.Buffer
		b := &runtimeBackend{root: "/runtime", runsc: runsc, stderr: &stderr}
		status, err := b.exec(execRequest{
			target:      selector{container: "web", branch: "main"},
			execID:      "exec-test",
			args:        []string{"cat"},
			detach:      true,
			interactive: interactive,
		})
		if err != nil || status != 42 {
			t.Errorf("detached exec, interactive %t: status=%d err=%v stderr=%q", interactive, status, err, stderr.String())
		}
	}
}

func TestRuntimeBackendExecForwardsProcessFile(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" = "--root" ] && [ "$2" = "/runtime" ] &&
   [ "$3" = "exec" ] && [ "$4" = "--ttc-allow-stopped-sandbox" ] &&
   [ "$5" = "--branch" ] && [ "$6" = "child" ] &&
   [ "$7" = "--exec-id" ] && [ "$8" = "exec-test" ] &&
   [ "$9" = "--internal-console" ] && [ "${10}" = "ttc-exec-test" ] &&
   [ "${11}" = "--process" ] && [ "${12}" = "/process.json" ] &&
   [ "${13}" = "web" ] && [ -z "${14}" ]; then
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	var stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, stderr: &stderr}
	status, err := b.exec(execRequest{
		target:      selector{container: "web", branch: "child"},
		execID:      "exec-test",
		processPath: "/process.json",
	})
	if err != nil || status != 0 {
		t.Fatalf("exec --process returned status=%d err=%v stderr=%q", status, err, stderr.String())
	}
}

func TestRuntimeBackendTerminalExecUsesClientTERM(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
case " $* " in
  *" --env TERM=tmux-256color "*) ;;
  *) echo "client TERM missing: $*" >&2; exit 2 ;;
esac
case " $* " in
  *" --internal-console-terminal "*) ;;
  *) echo "terminal exec flags missing: $*" >&2; exit 2 ;;
esac
case " $* " in
  *" web true ") exit 0 ;;
  *) echo "terminal exec command missing: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	var stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, clientTERM: "tmux-256color", stderr: &stderr}
	status, err := b.exec(execRequest{
		target:   selector{container: "web", branch: "main"},
		args:     []string{"true"},
		terminal: true,
	})
	if err != nil || status != 0 {
		t.Fatalf("terminal exec returned status=%d err=%v stderr=%q", status, err, stderr.String())
	}
}

func TestRuntimeBackendTerminalExecPreservesExplicitTERM(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
case " $* " in
  *" --env TERM=screen-256color "*) ;;
  *) echo "explicit TERM missing: $*" >&2; exit 2 ;;
esac
case " $* " in
  *" --env TERM=xterm-256color "*) echo "client TERM overrode explicit TERM: $*" >&2; exit 2 ;;
esac
exit 0
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	var stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, clientTERM: "xterm-256color", stderr: &stderr}
	status, err := b.exec(execRequest{
		target:   selector{container: "web", branch: "main"},
		args:     []string{"true"},
		env:      []string{"TERM=screen-256color"},
		terminal: true,
	})
	if err != nil || status != 0 {
		t.Fatalf("terminal exec returned status=%d err=%v stderr=%q", status, err, stderr.String())
	}
}

// TestRuntimeBackendTerminalExecKeepsUnsetTERM checks that a terminal exec's
// --env TERM, which the client leaves bare when it has no TERM, unsets TERM
// rather than letting the client's terminal type set it, as Docker's does.
func TestRuntimeBackendTerminalExecKeepsUnsetTERM(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
case " $* " in
  *" --env TERM "*) ;;
  *) echo "unset TERM missing: $*" >&2; exit 2 ;;
esac
case " $* " in
  *" --env TERM="*) echo "client TERM set an unset TERM: $*" >&2; exit 2 ;;
esac
exit 0
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	var stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, clientTERM: "xterm-256color", stderr: &stderr}
	status, err := b.exec(execRequest{
		target:   selector{container: "web", branch: "main"},
		args:     []string{"true"},
		env:      []string{"TERM"},
		terminal: true,
	})
	if err != nil || status != 0 {
		t.Fatalf("terminal exec returned status=%d err=%v stderr=%q", status, err, stderr.String())
	}
}

func TestPurgeRuntimeDoesNotRequireBranchControlServer(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3" in
list)
	echo '[{"id":"private-source","pid":2468,"status":"running"}]'
	;;
timetravel)
	echo 'branch control server is unavailable' >&2
	exit 128
	;;
delete)
	if [ "$4" != "--force" ] || [ "$5" != "private-source" ]; then
		echo "unexpected delete: $*" >&2
		exit 2
	fi
	touch "$0.deleted"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc}
	if err := b.purgeRuntime("private-source"); err != nil {
		t.Fatalf("purgeRuntime: %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Fatalf("runtime was not force-deleted: %v", err)
	}
}

// A sandbox whose container record is gone, such as with the TTC_ROOT that
// held it, lists by its ID; rm must remove it.
func TestRemoveSandboxWithoutRecord(t *testing.T) {
	dir := t.TempDir()
	exitedID := "2fee32cac1f1" + strings.Repeat("a", 52)
	runningID := "2fee7a11ce00" + strings.Repeat("b", 52)
	// A reaped child's PID names no process.
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	deleted := filepath.Join(dir, "deleted")
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
shift 2
case "$1 $2 $3" in
"list --format=json --sandbox")
	cat <<'EOF'
[{"id":"` + exitedID + `","pid":` + strconv.Itoa(child.Process.Pid) + `,"status":"stopped"},{"id":"` + runningID + `","pid":` + strconv.Itoa(os.Getpid()) + `,"status":"running"}]
EOF
	;;
"delete --force "*)
	echo "$3" >>"` + deleted + `"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataRoot, "containers"), 0700); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}

	if err := b.remove("2fee", false, false); err == nil || !strings.Contains(err.Error(), "multiple IDs found with provided prefix: 2fee") {
		t.Errorf("removing by a prefix of both sandboxes: err=%v, want Docker's ambiguous prefix", err)
	}
	if err := b.remove(runningID, false, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("removing a running sandbox without --force: err=%v, want a request for --force", err)
	}
	if err := b.remove(exitedID[:12], false, false); err != nil {
		t.Errorf("removing an exited sandbox by its short ID: %v", err)
	}
	if err := b.destroy(selector{container: runningID, branch: defaultBranchID}, true); err != nil {
		t.Errorf("force-removing a running sandbox's main branch: %v", err)
	}
	if err := b.remove("missing", false, false); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("removing a missing container: err=%v, want %v", err, os.ErrNotExist)
	}
	got, err := os.ReadFile(deleted)
	if err != nil {
		t.Fatal(err)
	}
	if want := exitedID + "\n" + runningID + "\n"; string(got) != want {
		t.Errorf("deleted sandboxes %q, want %q", got, want)
	}
}

func TestRemoveStoppedRuntimeBeforeStart(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	case "$(cat "$0.mode")" in
	stopped|loader-exited|unknown) printf '[{"id":"web","pid":%s,"status":"stopped"}]\n' "$PPID" ;;
	running|dehydrated) printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$PPID" ;;
	stale) echo '[{"id":"web","pid":2147483647,"status":"running"}]' ;;
	transition)
		count=$(cat "$0.transition")
		if [ "$count" -lt 2 ]; then
			echo $((count + 1)) >"$0.transition"
			echo running >"$0.last"
			printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$PPID"
		else
			echo exited >"$0.last"
			printf '[{"id":"web","pid":%s,"status":"stopped"}]\n' "$PPID"
		fi
		;;
	absent) echo '[]' ;;
	esac
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	case "$(cat "$0.mode")" in
	stopped) echo '[{"ID":"main","State":"exited"}]' ;;
	running) echo '[{"ID":"main","State":"running"}]' ;;
	dehydrated) echo '[{"ID":"main","State":"dehydrated"}]' ;;
	loader-exited) echo '[{"ID":"main","State":"exited"},{"ID":"peer","State":"running"}]' ;;
	transition) printf '[{"ID":"main","State":"%s"}]\n' "$(cat "$0.last")" ;;
	*) echo "control server unavailable" >&2; exit 1 ;;
	esac
	exit 0
fi
if [ "$3" = "delete" ] && [ "$4" = "--force" ] && [ "$5" = "web" ]; then
	touch "$0.deleted"
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc}
	if err := os.WriteFile(runsc+".mode", []byte("stopped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.removeStoppedRuntime("web", false); err != nil {
		t.Fatalf("removeStoppedRuntime(stopped): %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Errorf("stopped runtime was not deleted: %v", err)
	}
	if err := os.Remove(runsc + ".deleted"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsc+".mode", []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.removeStoppedRuntime("web", false); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("removeStoppedRuntime(running)=%v, want already-running error", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); !os.IsNotExist(err) {
		t.Errorf("running runtime delete marker err=%v", err)
	}
	if err := os.WriteFile(runsc+".mode", []byte("stale\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.removeStoppedRuntime("web", false); err != nil {
		t.Fatalf("removeStoppedRuntime(stale): %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Errorf("stale runtime was not deleted: %v", err)
	}
	if err := os.Remove(runsc + ".deleted"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsc+".mode", []byte("transition\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsc+".transition", []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.removeStoppedRuntime("web", true); err != nil {
		t.Fatalf("removeStoppedRuntime(transition): %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Errorf("transitioned runtime was not deleted: %v", err)
	}
	if err := os.Remove(runsc + ".deleted"); err != nil {
		t.Fatal(err)
	}

	// The runtime's state is its loader branch's. A runtime whose loader
	// exited runs its other branches still, and one whose loader is
	// dehydrated, whose capture the start has made durable, runs none.
	for _, test := range []struct {
		mode    string
		deleted bool
		refusal string
	}{
		{mode: "loader-exited", refusal: `still runs branch "peer"`},
		{mode: "dehydrated", deleted: true},
		// A live Sentry that cannot list its branches may run any.
		{mode: "unknown", refusal: "already exited"},
	} {
		if err := os.WriteFile(runsc+".mode", []byte(test.mode+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		err := b.removeStoppedRuntime("web", false)
		if test.refusal == "" && err != nil {
			t.Errorf("removeStoppedRuntime(%s): %v", test.mode, err)
		}
		if test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
			t.Errorf("removeStoppedRuntime(%s)=%v, want %q", test.mode, err, test.refusal)
		}
		_, statErr := os.Stat(runsc + ".deleted")
		if deleted := statErr == nil; deleted != test.deleted {
			t.Errorf("removeStoppedRuntime(%s) deleted the runtime: %t, want %t", test.mode, deleted, test.deleted)
		}
		_ = os.Remove(runsc + ".deleted")
	}

	// A remote fork importing a branch into the runtime keeps it: the
	// removal waits for the import, then finds its branch running, which a
	// start goes beside.
	b.operations = &familyOperations{}
	if err := os.WriteFile(runsc+".mode", []byte("stopped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	made := b.operations.beginMaking("web", "peer")
	removed := make(chan error, 1)
	go func() { removed <- b.removeStoppedRuntime("web", false) }()
	select {
	case err := <-removed:
		t.Fatalf("removeStoppedRuntime went on during an import: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(runsc+".mode", []byte("loader-exited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	made()
	var running *runtimeStillRunsError
	if err := <-removed; !errors.As(err, &running) || running.branch != "peer" {
		t.Fatalf("removeStoppedRuntime after the import = %v, want the runtime still running the import's branch", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err == nil {
		t.Fatal("the runtime was deleted under an import")
	}
}

// A runtime its record says runs nothing is kept while it runs a branch the
// record does not name, as one a remote fork imports into it.
func TestProcessFreeRuntimeKeepsAnUnrecordedBranch(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$3" = "list" ]; then
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$PPID"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	case "$(cat "$0.mode")" in
	import) echo '[{"ID":"main","State":"exited"},{"ID":"import","State":"paused"}]' ;;
	recorded) echo '[{"ID":"main","State":"exited"}]' ;;
	esac
	exit 0
fi
if [ "$3" = "delete" ] && [ "$4" = "--force" ] && [ "$5" = "web" ]; then
	touch "$0.deleted"
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, operations: &familyOperations{}}
	info := ttcbundle.ContainerInfo{ID: "web", Name: "web", Branches: []ttcbundle.BranchInfo{{ID: "main", State: "exited"}}}
	for _, test := range []struct {
		mode    string
		deleted bool
	}{
		{mode: "import"},
		{mode: "recorded", deleted: true},
	} {
		if err := os.WriteFile(runsc+".mode", []byte(test.mode+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := b.deleteRuntimeIfProcessFree(info); err != nil {
			t.Fatalf("deleteRuntimeIfProcessFree(%s): %v", test.mode, err)
		}
		_, statErr := os.Stat(runsc + ".deleted")
		if deleted := statErr == nil; deleted != test.deleted {
			t.Errorf("deleteRuntimeIfProcessFree(%s) deleted the runtime: %t, want %t", test.mode, deleted, test.deleted)
		}
		_ = os.Remove(runsc + ".deleted")
	}
	// Nor is it released while a command makes a branch in it.
	made := b.operations.beginMaking("web", "import")
	defer made()
	if err := b.deleteRuntimeIfProcessFree(info); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err == nil {
		t.Error("the runtime was released while a command made a branch in it")
	}
}

// A removal that destroyed its branch in the Sentry and failed after leaves
// the branch recorded running; its retry must not ask the Sentry to prepare a
// branch it no longer has.
func TestRemovalRetryOfABranchItsSentryNoLongerHas(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$PPID"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	echo '[{"ID":"main","ParentID":"","State":"running","ForkMetrics":{"SourceDowntime":0,"Kernel":{"Total":0},"Total":0}}]'
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		Name: "web", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}, {ID: "child", ParentID: "main", State: "running"}},
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	if err := b.destroy(selector{container: "web", branch: "child"}, true); err != nil {
		t.Fatalf("retrying the removal of a branch the Sentry no longer has: %v", err)
	}
	info, err := ttcbundle.Store{Root: dataRoot}.LoadContainer("web")
	if err != nil {
		t.Fatalf("LoadContainer: %v", err)
	}
	if len(info.Branches) != 1 || info.Branches[0].ID != "main" {
		t.Errorf("branches after the removal: %+v, want main alone", info.Branches)
	}
}

// A removal of a branch marks it as being removed, by its runtime and its name
// there, from before it destroys the branch in the runtime until it has taken
// the branch's record, for a command racing it, which takes no lock of the
// family, to wait out (see awaitRemoval).
func TestRemovalMarksItsBranchUntilItEnds(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	const id = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
	// The runtime lists its branches, as the removal reads what to destroy,
	// once the gate is open.
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	printf '[{"id":"` + id + `","pid":%s,"status":"running"}]\n' "$PPID"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "` + id + `" ] && [ "$5" = "branches" ]; then
	touch "$0.reached"
	while [ ! -e "$0.gate" ]; do sleep 0.01; done
	echo '[{"ID":"main","ParentID":"","State":"running","ForkMetrics":{"SourceDowntime":0,"Kernel":{"Total":0},"Total":0}}]'
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", id)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: id, Name: "demo", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}, {ID: "child", ParentID: "main", State: "running"}},
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, operations: &familyOperations{}}
	other := &runtimeBackend{}
	removed := make(chan error, 1)
	go func() { removed <- b.destroy(selector{container: "demo", branch: "child"}, true) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(runsc + ".reached"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the removal did not read its runtime's branches")
		}
	}
	if !b.operations.beingRemoved(id, "child", other) {
		t.Error("a removal under way left its branch unmarked")
	}
	if b.operations.beingRemoved(id, "main", other) || b.operations.beingRemoved(id, "child", b) {
		t.Error("a removal marked another branch, or a branch for itself to wait out")
	}
	if err := os.WriteFile(runsc+".gate", nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("removing demo@child: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the removal did not end")
	}
	if b.operations.beingRemoved(id, "child", other) {
		t.Error("a removal that ended left its branch marked")
	}
	info, err := ttcbundle.Store{Root: dataRoot}.LoadContainer(id)
	if err != nil {
		t.Fatalf("LoadContainer: %v", err)
	}
	if len(info.Branches) != 1 || info.Branches[0].ID != "main" {
		t.Errorf("branches after the removal: %+v, want main alone", info.Branches)
	}
}

// A live runtime that cannot list its branches may still run the one being
// removed: its removal fails, keeping its record, rather than take it for
// gone. A stopped runtime runs none, and its branch is removed.
func TestRemovalOfABranchOfARuntimeThatCannotListItsBranches(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	printf '[{"id":"web","pid":%s,"status":"%s"}]\n' "$PPID" "$(cat "$0.status")"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	echo "control server did not answer" >&2
	exit 1
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		Name: "web", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}, {ID: "child", ParentID: "main", State: "running"}},
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	branches := func() []string {
		t.Helper()
		info, err := ttcbundle.Store{Root: dataRoot}.LoadContainer("web")
		if err != nil {
			t.Fatalf("LoadContainer: %v", err)
		}
		var ids []string
		for _, branch := range info.Branches {
			ids = append(ids, branch.ID)
		}
		return ids
	}
	if err := os.WriteFile(runsc+".status", []byte("running"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.destroy(selector{container: "web", branch: "child"}, true); err == nil {
		t.Error("removed a branch of a live runtime that could not list its branches")
	}
	if got := branches(); !slices.Equal(got, []string{"main", "child"}) {
		t.Fatalf("branches after the failed removal: %v, want main and child", got)
	}
	if err := os.WriteFile(runsc+".status", []byte("stopped"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.destroy(selector{container: "web", branch: "child"}, true); err != nil {
		t.Errorf("removing a branch of a stopped runtime: %v", err)
	}
	if got := branches(); !slices.Equal(got, []string{"main"}) {
		t.Errorf("branches after the removal: %v, want main", got)
	}
}

// The removal of the branch a remote fork's runtime runs, beside a cold one
// that a removal on another node takes meanwhile, removes the runtime's record
// with the branch, as when the branch was its only one: it failed, "cannot
// retain an empty physical container record", having destroyed the branch's
// runtime, and the branch stayed, corrupted, with its runtime's record.
func TestRemovalOfARuntimesBranchAsAnotherNodeRemovesItsColdOne(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	// The runtime, fork-x, runs b; a is cold. Its deletion makes
	// runsc+".deleting", waits for runsc+".go", and leaves runsc+".deleted".
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	if [ -e "$0.deleted" ]; then
		echo '[]'
	else
		printf '[{"id":"fork-x","pid":%s,"status":"running"}]\n' "$PPID"
	fi
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "fork-x" ] && [ "$5" = "branches" ]; then
	echo '[{"ID":"b","ParentID":"","State":"running","ForkMetrics":{"SourceDowntime":0,"Kernel":{"Total":0},"Total":0}}]'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "fork-x" ] && [ "$5" = "prepare-stop" ] && [ "$6" = "b" ]; then
	exit 0
fi
if [ "$3" = "delete" ] && [ "$4" = "--force" ] && [ "$5" = "fork-x" ]; then
	: > "$0.deleting"
	i=0
	while [ ! -e "$0.go" ] && [ $i -lt 2000 ]; do
		sleep 0.01
		i=$((i + 1))
	done
	: > "$0.deleted"
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	write := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		bundleDir := filepath.Join(dataRoot, "containers", info.ID, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		info.BundleDir = bundleDir
		if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", info.ID, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	write(ttcbundle.ContainerInfo{
		ID: "family", Name: "web", State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, NodeID: "node-b", State: "running"}},
	})
	write(ttcbundle.ContainerInfo{
		ID: "fork-x", Name: "fork-x", State: "running",
		DistributedFamilyID: "family", DistributedPhysicalRuntime: true,
		Branches: []ttcbundle.BranchInfo{
			{ID: "a", ParentID: defaultBranchID, State: "dehydrated"},
			{ID: "b", ParentID: "a", NodeID: "node-a", State: "running"},
		},
	})
	placements, err := cluster.OpenPlacementStore(filepath.Join(dataRoot, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	placed := make(map[string]*cluster.PlacementRecord)
	for _, branch := range []string{"a", "b"} {
		record, err := placements.Create(cluster.PlacementRecord{
			FamilyID: "family", FamilyName: "web", BranchID: branch,
			PhysicalContainer: "fork-x", PhysicalBranch: branch,
			OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		placed[branch] = record
	}
	b := &runtimeBackend{
		root: "/runtime", runsc: runsc, dataRoot: dataRoot, localRoot: t.TempDir(), nodeID: "node-a",
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{placements: placements, transactions: &listedTransactions{}},
	}
	removed := make(chan error, 1)
	go func() {
		removed <- b.destroy(selector{container: "web", branch: "b"}, true)
	}()
	// Another node removes a while b's runtime goes.
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(runsc + ".deleting"); err == nil {
			break
		}
		select {
		case err := <-removed:
			t.Fatalf("the removal of b returned before it deleted its runtime: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the removal of b did not delete its runtime")
		}
		time.Sleep(10 * time.Millisecond)
	}
	store := ttcbundle.Store{Root: dataRoot}
	if err := store.RemoveBranchRecord("fork-x", "a"); err != nil {
		t.Fatalf("removing a, as another node does: %v", err)
	}
	if err := placements.Remove("family", "a", placed["a"].Generation); err != nil {
		t.Fatalf("removing the placement of a: %v", err)
	}
	if err := os.WriteFile(runsc+".go", nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("removing b: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of b did not return")
	}
	if info, err := store.LoadRuntimeContainer("fork-x"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the runtime's record remains, with branches %+v (%v)", info.Branches, err)
	}
	if record, err := placements.Lookup("family", "b"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the placement of b remains: %+v (%v)", record, err)
	}
}

// importingRuntimeFixture is a remote fork's runtime, fork-x, on node-a, whose
// record has one branch, b, running, while remote forks import c, in
// transaction tx1, and d, in tx2, into it. Its runtime runs b until
// `timetravel fork-x destroy-reclaim b`, and c while runsc+".made-c" exists,
// which the fixture creates: c's import is made, d's is not. `delete --force
// fork-x` creates runsc+".deleting", waits while runsc+".hold" exists, and
// creates runsc+".deleted", after which the runtime is gone. The fake runsc
// logs the commands it runs to runsc+".log", which runscLog returns.
func importingRuntimeFixture(t *testing.T) (b *runtimeBackend, runsc string, store ttcbundle.Store, placements *cluster.PlacementStore, runscLog func() string) {
	t.Helper()
	dir := t.TempDir()
	runsc = filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
shift 2
echo "$*" >> "$0.log"
branch() {
	printf '{"ID":"%s","ParentID":"","State":"running","ForkMetrics":{"SourceDowntime":0,"Kernel":{"Total":0},"Total":0}}' "$1"
}
case "$*" in
list*)
	if [ -e "$0.deleted" ]; then
		echo '[]'
	else
		printf '[{"id":"fork-x","pid":%s,"status":"running"}]\n' "$PPID"
	fi
	;;
"timetravel fork-x branches")
	listed=""
	if [ ! -e "$0.reclaimed" ]; then
		listed=$(branch b)
	fi
	if [ -e "$0.made-c" ]; then
		listed="$listed${listed:+,}$(branch c)"
	fi
	echo "[$listed]"
	;;
"timetravel fork-x prepare-stop b")
	;;
"timetravel fork-x destroy-reclaim b")
	: > "$0.reclaimed"
	;;
"delete --force fork-x")
	: > "$0.deleting"
	i=0
	while [ -e "$0.hold" ] && [ $i -lt 2000 ]; do
		sleep 0.01
		i=$((i + 1))
	done
	: > "$0.deleted"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	if err := os.WriteFile(runsc+".made-c", nil, 0600); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(dir, "data")
	write := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		bundleDir := filepath.Join(dataRoot, "containers", info.ID, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		info.BundleDir = bundleDir
		if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", info.ID, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	write(ttcbundle.ContainerInfo{
		ID: "family", Name: "web", State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, NodeID: "node-b", State: "running"}},
	})
	write(ttcbundle.ContainerInfo{
		ID: "fork-x", Name: "fork-x", State: "running",
		DistributedFamilyID: "family", DistributedPhysicalRuntime: true,
		Branches: []ttcbundle.BranchInfo{{ID: "b", ParentID: defaultBranchID, NodeID: "node-a", State: "running"}},
		DistributedForkImports: map[string]ttcbundle.DistributedForkImport{
			"tx1": {
				BranchID: "c", ParentID: defaultBranchID, FilesystemBranch: ttcvolume.ScopedBranchID("family", "c"),
				State: "running", SourceNode: "node-b", TargetNode: "node-a",
			},
			"tx2": {
				BranchID: "d", ParentID: defaultBranchID, FilesystemBranch: ttcvolume.ScopedBranchID("family", "d"),
				State: "running", SourceNode: "node-b", TargetNode: "node-a",
			},
		},
	})
	var err error
	placements, err = cluster.OpenPlacementStore(filepath.Join(dataRoot, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "web", BranchID: "b",
		PhysicalContainer: "fork-x", PhysicalBranch: "b",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	b = &runtimeBackend{
		root: "/runtime", runsc: runsc, dataRoot: dataRoot, localRoot: t.TempDir(), nodeID: "node-a",
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{placements: placements, transactions: &listedTransactions{}},
	}
	runscLog = func() string {
		data, err := os.ReadFile(runsc + ".log")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(data)
	}
	return b, runsc, ttcbundle.Store{Root: dataRoot}, placements, runscLog
}

// destroyedAny reports whether the fake runsc of importingRuntimeFixture,
// which logged commands, was asked to stop, destroy or delete anything.
func destroyedAny(commands string) bool {
	return strings.Contains(commands, "prepare-stop") || strings.Contains(commands, "destroy") || strings.Contains(commands, "delete")
}

// A removal of the last branch that a remote fork's runtime records, while
// remote forks import branches into the runtime, waits for them without the
// lifecycle lock, and once one is published, takes the branch from beside
// it. Taking the branch at once, it destroyed the branch's runtime and then
// failed, "cannot retain an empty physical container record".
//
// +checklocksignore: the test takes the request's lifecycle lock back with
// TryLock, which checklocks cannot follow.
func TestRemovalBesideAnImportWaitsForItsPublication(t *testing.T) {
	saved := importSettleWait
	importSettleWait = 10 * time.Second
	defer func() { importSettleWait = saved }()
	b, _, store, placements, runscLog := importingRuntimeFixture(t)
	// The request's lifecycle lock, which it holds.
	var lifecycle sync.Mutex
	lifecycle.Lock()
	b.lifecycleLockHeld = true
	b.lifecycleHold = &lifecycleHold{
		acquire: func() func() {
			lifecycle.Lock()
			return lifecycle.Unlock
		},
		release: lifecycle.Unlock,
	}
	removed := make(chan error, 1)
	go func() {
		removed <- b.destroy(selector{container: "web", branch: "b"}, true)
	}()
	deadline := time.Now().Add(15 * time.Second)
	for !lifecycle.TryLock() {
		select {
		case err := <-removed:
			t.Fatalf("the removal returned before the imports were published: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the removal did not give up the lifecycle lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	lifecycle.Unlock()
	if destroyedAny(runscLog()) {
		t.Fatalf("the removal destroyed before the imports were published:\n%s", runscLog())
	}
	// c's import is published; d's goes on.
	if _, err := store.PublishDistributedForkTarget("fork-x", "tx1"); err != nil {
		t.Fatalf("publishing c: %v", err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("removing b: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of b did not return")
	}
	if lifecycle.TryLock() {
		lifecycle.Unlock()
		t.Error("the removal returned without the lifecycle lock")
	} else {
		b.lifecycleHold.unlock()
	}
	info, err := store.LoadRuntimeContainer("fork-x")
	if err != nil {
		t.Fatalf("the runtime's record went with b: %v", err)
	}
	var recorded []string
	for _, branch := range info.Branches {
		recorded = append(recorded, branch.ID)
	}
	if !slices.Equal(recorded, []string{"c"}) {
		t.Errorf("the runtime's record has branches %v, want c", recorded)
	}
	if _, pending := info.DistributedForkImports["tx2"]; !pending || len(info.DistributedForkImports) != 1 {
		t.Errorf("the runtime's record has imports %v, want tx2's", info.DistributedForkImports)
	}
	if got := runscLog(); !strings.Contains(got, "timetravel fork-x destroy-reclaim b\n") || strings.Contains(got, "delete") {
		t.Errorf("the removal did not destroy b alone:\n%s", got)
	}
	if record, err := placements.Lookup("family", "b"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the placement of b remains: %+v (%v)", record, err)
	}
}

// Once the imports going into a remote fork's runtime are canceled, a removal
// that waited for them takes the runtime whole with its last branch.
func TestRemovalBesideCanceledImportsRemovesTheRuntime(t *testing.T) {
	b, runsc, store, placements, runscLog := importingRuntimeFixture(t)
	removed := make(chan error, 1)
	go func() {
		removed <- b.destroy(selector{container: "web", branch: "b"}, true)
	}()
	select {
	case err := <-removed:
		t.Fatalf("the removal returned before the imports were canceled: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if destroyedAny(runscLog()) {
		t.Fatalf("the removal destroyed before the imports were canceled:\n%s", runscLog())
	}
	// The cancels release c's branch from the runtime, and the imports go.
	if err := os.Remove(runsc + ".made-c"); err != nil {
		t.Fatal(err)
	}
	for _, transaction := range []string{"tx1", "tx2"} {
		if err := store.RemoveDistributedForkTarget("fork-x", transaction); err != nil {
			t.Fatalf("canceling %s: %v", transaction, err)
		}
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("removing b: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of b did not return")
	}
	if info, err := store.LoadRuntimeContainer("fork-x"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the runtime's record remains, with branches %+v (%v)", info.Branches, err)
	}
	if got := runscLog(); !strings.Contains(got, "delete --force fork-x\n") {
		t.Errorf("the removal did not delete the runtime:\n%s", got)
	}
	if record, err := placements.Lookup("family", "b"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the placement of b remains: %+v (%v)", record, err)
	}
}

// A removal that the imports beside its branch outlast, that holds a
// lifecycle lock it cannot give up, or whose client leaves, is refused, having
// destroyed nothing, and holds the lock again once it returns. Holding a lock
// it cannot give up, it is refused at once, rather than make every command of
// the node wait for the imports.
func TestRemovalBesideAnImportThatGoesOnIsRefused(t *testing.T) {
	saved := importSettleWait
	defer func() { importSettleWait = saved }()
	const refused = "a remote fork is importing a branch beside web@b; try again when that finishes"
	gone := make(chan struct{})
	close(gone)
	for _, test := range []struct {
		name       string
		wait       time.Duration
		giveUpOK   bool
		clientGone <-chan struct{}
		want       string
	}{
		{name: "outlasted", wait: 300 * time.Millisecond, giveUpOK: true, want: refused},
		{name: "lock held", wait: time.Hour, giveUpOK: false, want: refused},
		{name: "client gone", wait: 300 * time.Millisecond, giveUpOK: true, clientGone: gone, want: "the client left while a remote fork was importing a branch beside web@b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			importSettleWait = test.wait
			b, _, store, _, runscLog := importingRuntimeFixture(t)
			var lifecycle sync.Mutex
			lifecycle.Lock()
			b.lifecycleLockHeld = true
			if test.giveUpOK {
				b.lifecycleHold = &lifecycleHold{
					acquire: func() func() {
						lifecycle.Lock()
						return lifecycle.Unlock
					},
					release: lifecycle.Unlock,
				}
			}
			b.clientGone = test.clientGone
			removed := make(chan error, 1)
			go func() {
				removed <- b.destroy(selector{container: "web", branch: "b"}, true)
			}()
			var err error
			select {
			case err = <-removed:
			case <-time.After(30 * time.Second):
				t.Fatal("the removal of b did not return")
			}
			if err == nil || err.Error() != test.want {
				t.Fatalf("removing b: %v, want %q", err, test.want)
			}
			if lifecycle.TryLock() {
				t.Error("the removal returned without the lifecycle lock")
			}
			if destroyedAny(runscLog()) {
				t.Errorf("the refused removal destroyed:\n%s", runscLog())
			}
			info, err := store.LoadRuntimeContainer("fork-x")
			if err != nil {
				t.Fatalf("loading the runtime's record: %v", err)
			}
			if len(info.Branches) != 1 || info.Branches[0].ID != "b" || len(info.DistributedForkImports) != 2 {
				t.Errorf("the runtime's record has branches %+v and imports %v, want b's and two", info.Branches, info.DistributedForkImports)
			}
		})
	}
}

// setImports rewrites the record of importingRuntimeFixture's runtime with
// imports going into it.
func setImports(t *testing.T, store ttcbundle.Store, imports map[string]ttcbundle.DistributedForkImport) {
	t.Helper()
	info, err := store.LoadRuntimeContainer("fork-x")
	if err != nil {
		t.Fatal(err)
	}
	info.DistributedForkImports = imports
	if err := writeCurrentBundleFixture(filepath.Join(store.Root, "containers", "fork-x", "container.json"), info); err != nil {
		t.Fatal(err)
	}
}

// A removal of the last branch of a remote fork's runtime, which found no
// import going into it, waits for an import making its branch in the runtime
// meanwhile, and then removes the branch from beside the import's. Removed
// whole, the runtime took the import's branch with it, and the import's
// publication, which found the runtime's record gone, was tried for two
// minutes.
func TestRemovalOfARuntimesLastBranchWaitsForAnImportBeingMade(t *testing.T) {
	b, runsc, store, placements, runscLog := importingRuntimeFixture(t)
	setImports(t, store, nil)
	if err := os.Remove(runsc + ".made-c"); err != nil {
		t.Fatal(err)
	}
	b.operations = &familyOperations{}
	// An import reserved after the removal read the record makes c.
	made := b.operations.beginMaking("fork-x", "c")
	removed := make(chan error, 1)
	go func() {
		removed <- b.destroy(selector{container: "web", branch: "b"}, true)
	}()
	select {
	case err := <-removed:
		made()
		t.Fatalf("the removal returned while an import made its branch: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if destroyedAny(runscLog()) {
		made()
		t.Fatalf("the removal destroyed while an import made its branch:\n%s", runscLog())
	}
	setImports(t, store, map[string]ttcbundle.DistributedForkImport{
		"tx1": {
			BranchID: "c", ParentID: defaultBranchID, FilesystemBranch: ttcvolume.ScopedBranchID("family", "c"),
			State: "running", SourceNode: "node-b", TargetNode: "node-a",
		},
	})
	if err := os.WriteFile(runsc+".made-c", nil, 0600); err != nil {
		t.Fatal(err)
	}
	made()
	select {
	case err := <-removed:
		t.Fatalf("the removal returned before the import was published: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := store.PublishDistributedForkTarget("fork-x", "tx1"); err != nil {
		t.Fatalf("publishing c: %v", err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("removing b: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of b did not return")
	}
	info, err := store.LoadRuntimeContainer("fork-x")
	if err != nil {
		t.Fatalf("the runtime's record went with b: %v", err)
	}
	if len(info.Branches) != 1 || info.Branches[0].ID != "c" {
		t.Errorf("the runtime's record has branches %+v, want c", info.Branches)
	}
	if got := runscLog(); !strings.Contains(got, "timetravel fork-x destroy-reclaim b\n") || strings.Contains(got, "delete") {
		t.Errorf("the removal did not destroy b alone:\n%s", got)
	}
	if record, err := placements.Lookup("family", "b"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the placement of b remains: %+v (%v)", record, err)
	}
}

// removeRuntimeWhole keeps a runtime that an import, reserved since its
// record was read, is going into, and reports it.
func TestRuntimeRemovedWholeKeepsOneAnImportGoesInto(t *testing.T) {
	b, _, store, placements, runscLog := importingRuntimeFixture(t)
	info, err := store.LoadRuntimeContainer("fork-x")
	if err != nil {
		t.Fatal(err)
	}
	// As the removal read it, before the imports were reserved.
	info.DistributedForkImports = nil
	importing, err := b.removeRuntimeWhole(selector{container: "fork-x", branch: "b"}, &info, "family", selector{container: "web", branch: "b"})
	if err != nil || !importing {
		t.Fatalf("removing the runtime whole: importing %v, %v; want importing", importing, err)
	}
	if destroyedAny(runscLog()) {
		t.Errorf("the removal destroyed:\n%s", runscLog())
	}
	if _, err := store.LoadRuntimeContainer("fork-x"); err != nil {
		t.Errorf("the runtime's record went: %v", err)
	}
	if _, err := placements.Lookup("family", "b"); err != nil {
		t.Errorf("the placement of b went: %v", err)
	}
}

// removeEmptiedPhysicalRuntime leaves a runtime that an import is making a
// branch in, and reports that it did not remove it.
func TestEmptiedRuntimeThatAnImportIsMakingABranchInStays(t *testing.T) {
	b, _, store, placements, runscLog := importingRuntimeFixture(t)
	setImports(t, store, nil)
	b.operations = &familyOperations{}
	made := b.operations.beginMaking("fork-x", "c")
	defer made()
	removed, err := b.removeEmptiedPhysicalRuntime(selector{container: "fork-x", branch: "b"}, "family", selector{container: "web", branch: "b"})
	if removed || err != nil {
		t.Fatalf("removing the emptied runtime: removed %v, %v; want neither", removed, err)
	}
	if destroyedAny(runscLog()) {
		t.Errorf("the removal destroyed:\n%s", runscLog())
	}
	if _, err := store.LoadRuntimeContainer("fork-x"); err != nil {
		t.Errorf("the runtime's record went: %v", err)
	}
	if _, err := placements.Lookup("family", "b"); err != nil {
		t.Errorf("the placement of b went: %v", err)
	}
}

// An import making its branch in a runtime that a removal is taking whole
// waits for the removal to end, and finds the runtime gone, rather than make
// its branch in a runtime about to go.
func TestAnImportWaitsOutTheWholeRemovalOfItsRuntime(t *testing.T) {
	b, runsc, store, _, _ := importingRuntimeFixture(t)
	setImports(t, store, nil)
	if err := os.Remove(runsc + ".made-c"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsc+".hold", nil, 0600); err != nil {
		t.Fatal(err)
	}
	b.operations = &familyOperations{}
	removed := make(chan error, 1)
	go func() {
		removed <- b.destroy(selector{container: "web", branch: "b"}, true)
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(runsc + ".deleting"); err == nil {
			break
		}
		select {
		case err := <-removed:
			t.Fatalf("the removal of b returned before it deleted its runtime: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the removal of b did not delete its runtime")
		}
		time.Sleep(10 * time.Millisecond)
	}
	making := make(chan func(), 1)
	go func() {
		making <- b.operations.beginMaking("fork-x", "c")
	}()
	select {
	case made := <-making:
		made()
		t.Fatal("an import made its branch in a runtime being removed whole")
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.Remove(runsc + ".hold"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("removing b: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of b did not return")
	}
	select {
	case made := <-making:
		made()
	case <-time.After(30 * time.Second):
		t.Fatal("the import did not go on once the removal ended")
	}
	if info, err := store.LoadRuntimeContainer("fork-x"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the runtime's record remains, with branches %+v (%v)", info.Branches, err)
	}
}

// A remote fork's reservation of its import into a runtime waits for a
// release of the runtime under way to end before it reads the runtime's
// record, and keeps a release from beginning until the record names the
// import. Reserved into the record of a runtime that a removal of its last
// branch was deleting whole, the import found the record gone when it made
// its branch, and its fork failed.
func TestAnImportsReservationWaitsOutTheReleaseOfItsRuntime(t *testing.T) {
	b, _, store, _, _ := importingRuntimeFixture(t)
	setImports(t, store, nil)
	b.operations = &familyOperations{}
	r := &daemonTargetRuntime{backend: b, nodeID: "node-a"}
	source, err := store.LoadRuntimeContainer("family")
	if err != nil {
		t.Fatal(err)
	}
	reserve := func(transaction, branch string) <-chan error {
		reserved := make(chan error, 1)
		go func() {
			_, err := r.reserveImport(context.Background(), ttcbundle.DistributedForkOptions{
				SourceContainer: "family", TargetName: "fork-x",
				TargetBranch: transaction + "-" + branch, VisibleBranch: branch,
				ParentBranch: defaultBranchID, TransactionID: transaction,
				NodeID: "node-a", SourceNode: "node-b", Source: &source,
			})
			reserved <- err
		}()
		return reserved
	}
	imported := func(transaction string) bool {
		t.Helper()
		info, err := store.LoadRuntimeContainer("fork-x")
		if err != nil {
			t.Fatal(err)
		}
		_, ok := info.DistributedForkImports[transaction]
		return ok
	}
	awaitReserved := func(reserved <-chan error) {
		t.Helper()
		select {
		case err := <-reserved:
			if err != nil {
				t.Fatalf("reserving the import: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the reservation did not return")
		}
	}

	// A release under way, as a removal's taking the runtime whole.
	released, ok := b.operations.beginRelease("fork-x")
	if !ok {
		t.Fatal("the runtime could not be released")
	}
	reserved := reserve("tx3", "e")
	select {
	case err := <-reserved:
		released()
		t.Fatalf("the import was reserved while its runtime was being released: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if imported("tx3") {
		t.Error("the import went into the record of a runtime being released")
	}
	released()
	awaitReserved(reserved)
	if !imported("tx3") {
		t.Error("the runtime's record does not name the import")
	}

	// A release beginning while the reservation writes the record, which
	// the lock on the record holds up.
	lock, err := os.OpenFile(filepath.Join(store.Root, "containers", "fork-x", ".metadata.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	reserved = reserve("tx4", "f")
	deadline := time.Now().Add(15 * time.Second)
	for !b.operations.beingMade("fork-x", "f") {
		if time.Now().After(deadline) {
			t.Fatal("the reservation did not mark the branch it makes")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if done, ok := b.operations.beginRelease("fork-x"); ok {
		done()
		t.Error("the runtime was released while an import was being reserved into it")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	awaitReserved(reserved)
	if !imported("tx4") {
		t.Error("the runtime's record does not name the second import")
	}
	if done, ok := b.operations.beginRelease("fork-x"); ok {
		done()
	} else {
		t.Error("the reservation's mark outlived it")
	}
}

// interruptedDehydrationFixture is a standalone family, web, whose branch main
// is recorded as dehydrating while its Sentry holds a capture that was never
// made durable: what ttcd leaves if it dies in the middle of a dehydration.
// The fake runsc records a rehydration by creating runsc+".rehydrated" and a
// runtime deletion by creating runsc+".deleted". images are the capture's
// incomplete image directories.
func interruptedDehydrationFixture(t *testing.T) (runsc, dataRoot string, images []string) {
	t.Helper()
	dir := t.TempDir()
	runsc = filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3" in
list)
	printf '[{"id":"web","pid":%s,"status":"stopped"}]\n' "$PPID"
	;;
timetravel)
	if [ "$4" != "web" ]; then
		echo "unexpected family: $*" >&2
		exit 2
	fi
	case "$5" in
	branches)
		state=dehydrated
		[ -f "$0.rehydrated" ] && state=running
		printf '[{"ID":"main","State":"%s"}]\n' "$state"
		;;
	rehydrate)
		[ "$6" = "main" ] || exit 2
		touch "$0.rehydrated"
		;;
	*)
		echo "unexpected timetravel command: $*" >&2
		exit 2
		;;
	esac
	;;
delete)
	touch "$0.deleted"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	dataRoot = filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := ttcbundle.BranchInfo{ID: "main", FilesystemBranch: "main", State: "dehydrating"}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: bundleDir, State: "dehydrating", Branches: []ttcbundle.BranchInfo{branch},
	}); err != nil {
		t.Fatal(err)
	}
	memoryRoot := filepath.Join(containerDir, "memory", "dehydrated")
	key := ttcbundle.MemoryBranchKey(branch)
	for _, name := range []string{key, "." + key + "-interrupted"} {
		path := filepath.Join(memoryRoot, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		images = append(images, path)
	}
	return runsc, dataRoot, images
}

func TestReconcileInterruptedStandaloneDehydrationRollsBackLiveCapture(t *testing.T) {
	runsc, dataRoot, images := interruptedDehydrationFixture(t)
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	complete, err := b.reconcileInterruptedStandaloneLifecycles()
	if err != nil {
		t.Fatalf("reconcileInterruptedStandaloneLifecycles: %v", err)
	}
	if !complete {
		t.Fatal("completed rollback was reported as still transitioning")
	}
	if _, err := os.Stat(runsc + ".rehydrated"); err != nil {
		t.Fatalf("Sentry capture was not rehydrated: %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); !os.IsNotExist(err) {
		t.Fatalf("live rolled-back runtime was deleted: %v", err)
	}
	stored, err := (ttcbundle.Store{Root: dataRoot}).LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Branches[0].State; got != "running" {
		t.Fatalf("persistent branch state=%q, want running", got)
	}
	for _, path := range images {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("interrupted dehydration path %q remains: %v", path, err)
		}
	}
}

// A dehydration of a rehydrated branch interrupted once it published its
// capture's image, and before it recorded the capture's roots, left a record
// that names the image the branch was rehydrated from, with its control root,
// as the branch's Kernel still read from that image. Reconciliation took it
// for the capture's: it committed the branch dehydrated and deleted the
// runtime that held the capture, and the branch could not be rehydrated. The
// dehydration is rolled back instead, as one that published nothing is: the
// runtime rehydrates the capture it holds, or, if the runtime is gone, the
// branch has exited, and the image goes. So is one whose image's control
// state cannot be read.
func TestReconcileRollsBackADehydrationThatRecordedNoCapture(t *testing.T) {
	for _, test := range []struct {
		gone    bool
		control string
	}{
		{control: `{"snapshot_id":9}` + "\n"},
		{gone: true, control: `{"snapshot_id":9}` + "\n"},
		{control: "capture\n"},
	} {
		gone := test.gone
		runsc, dataRoot, images := interruptedDehydrationFixture(t)
		if gone {
			script := "#!/bin/sh\ncase \"$3\" in\nlist) echo '[]' ;;\n*) echo \"unexpected command: $*\" >&2; exit 2 ;;\nesac\n"
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
		}
		containerDir := filepath.Join(dataRoot, "containers", "web")
		branch := ttcbundle.BranchInfo{
			ID: "main", FilesystemBranch: "main", State: "dehydrating",
			SnapshotID: 7, MemoryRoots: []string{"memory/0000000000000007/0"}, MemoryRootObjects: []string{"object-7"},
			ControlRoot: "control/capture/0000000000000007", ControlRootObject: "control-object-7",
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
			ID: "web", Name: "web", BundleDir: filepath.Join(containerDir, "bundle"), State: "dehydrating", Branches: []ttcbundle.BranchInfo{branch},
		}); err != nil {
			t.Fatal(err)
		}
		// The published image is the capture's, of snapshot 9.
		captureDir := memoryBranchDir(dataRoot, "web", "dehydrated", branch)
		for name, data := range map[string]string{"control.json": test.control, "metadata.state": "capture\n"} {
			if err := os.WriteFile(filepath.Join(captureDir, name), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
		if _, err := b.reconcileInterruptedStandaloneLifecycles(); err != nil {
			t.Fatalf("runtime gone %t, control state %q: reconcileInterruptedStandaloneLifecycles: %v", gone, test.control, err)
		}
		stored, err := (ttcbundle.Store{Root: dataRoot}).LoadContainer("web")
		if err != nil {
			t.Fatal(err)
		}
		want := "running"
		if gone {
			want = "exited"
		}
		if got := stored.Branches[0].State; got != want {
			t.Errorf("runtime gone %t, control state %q: branch state %q, want %q", gone, test.control, got, want)
		}
		if _, err := os.Stat(runsc + ".rehydrated"); (err == nil) == gone {
			t.Errorf("runtime gone %t, control state %q: the runtime rehydrated the capture: %t", gone, test.control, err == nil)
		}
		if _, err := os.Stat(runsc + ".deleted"); !os.IsNotExist(err) {
			t.Errorf("runtime gone %t, control state %q: the runtime was deleted: %v", gone, test.control, err)
		}
		for _, path := range images {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("runtime gone %t, control state %q: the interrupted dehydration's image %q remains: %v", gone, test.control, path, err)
			}
		}
	}
}

// A dehydration a long operation is making durable looks, to reconciliation,
// like one a crash interrupted. It is the operation's to finish, not
// reconciliation's to roll back.
func TestReconcileLeavesALongOperationsDehydrationAlone(t *testing.T) {
	runsc, dataRoot, images := interruptedDehydrationFixture(t)
	var operations familyOperations
	if err := operations.begin(&familyOperation{id: "web", name: "web", longOperation: longOperation{branch: "main", state: "dehydrating", shown: true}}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, operations: &operations}
	complete, err := b.reconcileInterruptedStandaloneLifecycles()
	if err != nil {
		t.Fatalf("reconcileInterruptedStandaloneLifecycles: %v", err)
	}
	if complete {
		t.Error("reconciliation was reported complete while a long operation works on the family")
	}
	for _, mark := range []string{".rehydrated", ".deleted"} {
		if _, err := os.Stat(runsc + mark); !os.IsNotExist(err) {
			t.Errorf("reconciliation changed the runtime a long operation works on (%s): %v", mark, err)
		}
	}
	stored, err := (ttcbundle.Store{Root: dataRoot}).LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Branches[0].State; got != "dehydrating" {
		t.Errorf("persistent branch state=%q, want dehydrating", got)
	}
	for _, path := range images {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the capture's image %q was removed: %v", path, err)
		}
	}
}

// A run, a create or a restore that fails after making its family removes
// the family with the anonymous volumes made for it, which no one else can
// name, and keeps its named volumes: a run whose container did not start
// left its anonymous volume for good.
func TestRemoveNewFamilyRemovesItsAnonymousVolumes(t *testing.T) {
	dataRoot := t.TempDir()
	manager, err := ttcvolume.OpenManager(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]string)
	for _, name := range []string{"anon-made", "named", "anon-other"} {
		repository, err := manager.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = repository.Info().ID
		if err := repository.Close(); err != nil {
			t.Fatal(err)
		}
	}
	info := ttcbundle.ContainerInfo{
		ID: "made", Name: "made", State: "created",
		Branches: []ttcbundle.BranchInfo{{ID: "main", FilesystemBranch: "main", State: "created"}},
		Volumes: []ttcbundle.ManagedVolume{
			{Name: "anon-made", ID: ids["anon-made"], Destination: "/data", Anonymous: true},
			{Name: "named", ID: ids["named"], Destination: "/named"},
		},
	}
	containerDir := filepath.Join(dataRoot, "containers", info.ID)
	info.BundleDir = filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{dataRoot: dataRoot}
	if err := backend.removeNewFamily(info); err != nil {
		t.Fatalf("removeNewFamily: %v", err)
	}
	if _, err := os.Lstat(containerDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the family's directory is still there: %v", err)
	}
	volumes, err := manager.List()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, volume := range volumes {
		names = append(names, volume.Name)
	}
	slices.Sort(names)
	if want := []string{"anon-other", "named"}; !slices.Equal(names, want) {
		t.Errorf("volumes after removing the family = %v, want %v", names, want)
	}
}

// ttcd killed after the Sentry made or renamed a branch, but before its record
// did, left the branch running unrecorded: exec and rm could not find it, and
// a fork could not take its name. Reconciliation gives a renamed branch, main
// too, its recorded name back, and destroys the rest but a branch being made.
// It reclaims no filesystem branch a record names, nor an empty one, which
// would be every branch's, and passes over a runtime it cannot list. It
// resumes a branch the Sentry has paused that its record runs, as a commit
// left one, and pauses one the Sentry runs that its record has paused, as an
// unrecorded resume left one, but a branch being made. It finishes the
// removal of a branch its record runs or pauses that the Sentry does not
// have, and whose filesystems are gone, as an unrecorded removal left one,
// but not of one whose filesystem branch is left, nor of one whose init's
// exit is to record, as an unrecorded stop left one, nor of one being made
// or removed.
func TestReconcileRuntimeBranchesWithRecords(t *testing.T) {
	fixture := func(t *testing.T) (*runtimeBackend, string, string) {
		dir := t.TempDir()
		runsc := filepath.Join(dir, "runsc")
		script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3" in
list)
	printf '[{"id":"web","pid":%s,"status":"running"},{"id":"wedged","pid":%s,"status":"running"},{"id":"orphan","pid":%s,"status":"running"},{"id":"cold","pid":%s,"status":"running"},{"id":"plain","pid":%s,"status":"running"}]\n' "$PPID" "$PPID" "$PPID" "$PPID" "$PPID"
	;;
timetravel)
	case "$5" in
	branches)
		# plain's runs its main alone.
		if [ "$4" = plain ]; then
			printf '[{"ID":"main","FilesystemBranch":"main","State":"running"}]\n'
			exit 0
		fi
		# orphan, which has no record, runs web's branches.
		if [ "$4" = wedged ]; then
			echo "$4 does not answer" >&2
			exit 1
		fi
		# cold's runtime a rehydration made anew.
		if [ "$4" = cold ]; then
			printf '[{"ID":"main","FilesystemBranch":"main","State":"paused","InitPID":1},{"ID":"b2","FilesystemBranch":"b-2","State":"running","InitPID":1}]\n'
			exit 0
		fi
		# rising's rehydration is done once settled.
		rising='"State":"rehydrating"'
		if [ -e "$0.settled" ]; then
			rising='"State":"running","InitPID":1'
		fi
		printf '[{"ID":"m0","FilesystemBranch":"main","State":"running"},{"ID":"dup","FilesystemBranch":"main","State":"running"},{"ID":"new","FilesystemBranch":"b-old","State":"running"},{"ID":"f4","FilesystemBranch":"b-f4","State":"running"},{"ID":"checkpoint-abc","FilesystemBranch":"b-ck","State":"paused"},{"ID":"nofs","State":"running"},{"ID":"mk","FilesystemBranch":"b-mk","State":"running"},{"ID":"held","FilesystemBranch":"b-held","State":"paused","InitPID":1},{"ID":"dozing","FilesystemBranch":"b-doze","State":"running"},{"ID":"mkd","FilesystemBranch":"b-mkd","State":"running"},{"ID":"napping","FilesystemBranch":"b-nap","State":"paused"},{"ID":"mkp","FilesystemBranch":"b-mkp","State":"paused"},{"ID":"live","FilesystemBranch":"b-live","State":"running"},{"ID":"risen","FilesystemBranch":"b-risen","State":"running","InitPID":1},{"ID":"woken","FilesystemBranch":"b-woken","State":"paused","InitPID":1},{"ID":"asleep","FilesystemBranch":"b-asleep","State":"dehydrated"},{"ID":"shell","FilesystemBranch":"b-shell","State":"running","InitState":"not-started"},{"ID":"rising","FilesystemBranch":"b-rising",%s}]\n' "$rising"
		;;
	page-load-status)
		printf '{"done":true}\n'
		;;
	rename|destroy-reclaim|resume|pause)
		echo "$4 $5 $6 $7" >> "$0.log"
		;;
	*)
		echo "unexpected timetravel command: $*" >&2
		exit 2
		;;
	esac
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
		if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		dataRoot := filepath.Join(dir, "data")
		// web's root filesystem repository, of its branches' filesystem
		// branches.
		upper := filepath.Join(dataRoot, "containers", "web", "rootfs-upper")
		if err := os.MkdirAll(filepath.Dir(upper), 0700); err != nil {
			t.Fatal(err)
		}
		manager, err := ttcvolume.OpenManager(dataRoot)
		if err != nil {
			t.Fatal(err)
		}
		repository, err := manager.CreatePrivate(upper, "rootfs-upper")
		if err != nil {
			t.Fatal(err)
		}
		for _, branch := range []string{"b-old", "b-f4", "b-ck", "b-mk", "b-kept"} {
			if err := repository.Fork(ttcvolume.MainBranch, branch); err != nil {
				t.Fatal(err)
			}
		}
		if err := repository.Close(); err != nil {
			t.Fatal(err)
		}
		repositories, err := json.Marshal([]specutils.TTCVolumeRepository{{
			Source: specutils.TTCRootfsUpperSource, Path: upper, Branch: ttcvolume.MainBranch,
			CopyMode: string(ttcvolume.CopyModeFull), Private: true,
		}})
		if err != nil {
			t.Fatal(err)
		}
		webConfig, err := json.Marshal(map[string]any{"annotations": map[string]string{specutils.AnnotationTTCVolumeRepositories: string(repositories)}})
		if err != nil {
			t.Fatal(err)
		}
		for _, info := range []ttcbundle.ContainerInfo{
			{ID: "web", Name: "web", State: "running", Branches: []ttcbundle.BranchInfo{
				{ID: "main", FilesystemBranch: "main", State: "running"},
				{ID: "old", FilesystemBranch: "b-old", State: "running"},
				{ID: "gone", FilesystemBranch: "b-gone", State: "exited"},
				{ID: "held", FilesystemBranch: "b-held", State: "running"},
				// The Sentry runs these, as a resume ttcd did not record left
				// dozing.
				{ID: "dozing", FilesystemBranch: "b-doze", State: "paused"},
				{ID: "mkd", FilesystemBranch: "b-mkd", State: "paused"},
				{ID: "napping", FilesystemBranch: "b-nap", State: "paused"},
				{ID: "mkp", FilesystemBranch: "b-mkp", State: "running"},
				{ID: "live", FilesystemBranch: "b-live", State: "running"},
				// The Sentry has none of these: a removal destroyed removed
				// and unparked, and their filesystem branches, and a stop
				// stopped, but none recorded it. kept's filesystem branch is
				// left, mkr is being made, and rmg removed.
				{ID: "removed", FilesystemBranch: "b-removed", State: "running"},
				{ID: "unparked", FilesystemBranch: "b-unparked", State: "paused"},
				{ID: "stopped", FilesystemBranch: "b-stopped", State: "running"},
				{ID: "kept", FilesystemBranch: "b-kept", State: "running"},
				{ID: "mkr", FilesystemBranch: "b-mkr", State: "running"},
				{ID: "rmg", FilesystemBranch: "b-rmg", State: "running"},
				// The Sentry rehydrated these, from the capture it held and
				// from the image, but ttcd recorded neither.
				{ID: "risen", FilesystemBranch: "b-risen", State: "dehydrated", StorageState: ttcbundle.StorageResident},
				{ID: "woken", FilesystemBranch: "b-woken", State: "dehydrated", StorageState: "local", SnapshotID: 7, ControlRoot: "memory/0000000000000007/control", ControlRootObject: "control"},
				{ID: "asleep", FilesystemBranch: "b-asleep", State: "dehydrated", StorageState: "local"},
				// A runtime made for shell, whose init process has not
				// started, and one rehydrating rising still.
				{ID: "shell", FilesystemBranch: "b-shell", State: "dehydrated", StorageState: "local"},
				{ID: "rising", FilesystemBranch: "b-rising", State: "dehydrated", StorageState: ttcbundle.StorageResident},
			}},
			// The runtime a rehydration made anew restored main, but neither
			// started nor ran it, and ran b2.
			{ID: "cold", Name: "cold", State: "dehydrated", Branches: []ttcbundle.BranchInfo{
				{ID: "main", FilesystemBranch: "main", State: "dehydrated", StorageState: "local"},
				{ID: "b2", FilesystemBranch: "b-2", State: "dehydrated", StorageState: "local"},
			}},
			// A runtime that cannot list its branches is shown its main alone,
			// which this one's record names no more.
			{ID: "wedged", Name: "wedged", State: "running", Branches: []ttcbundle.BranchInfo{
				{ID: "m1", FilesystemBranch: "main", State: "running"},
			}},
			// A family without repositories, whose Sentry does not have p1:
			// nothing tells that a removal left it so.
			{ID: "plain", Name: "plain", State: "running", Branches: []ttcbundle.BranchInfo{
				{ID: "main", FilesystemBranch: "main", State: "running"},
				{ID: "p1", FilesystemBranch: "b-p1", State: "running"},
			}},
		} {
			containerDir := filepath.Join(dataRoot, "containers", info.ID)
			info.BundleDir = filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			config := []byte("{}\n")
			if info.ID == "web" {
				config = webConfig
			}
			if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), config, 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
				t.Fatal(err)
			}
		}
		containerDir := filepath.Join(dataRoot, "containers", "web")
		for _, branch := range []ttcbundle.BranchInfo{{ID: "main", FilesystemBranch: "main"}, {ID: "f4", FilesystemBranch: "b-f4"}, {ID: "removed", FilesystemBranch: "b-removed"}} {
			if err := os.MkdirAll(filepath.Join(containerDir, "memory", "active", ttcbundle.MemoryBranchKey(branch)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(containerDir, "console"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(containerDir, "console", branch.ID+".log"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		// The wait status of the init stopped's stop ended.
		if err := ttcconsole.WriteWaitStatus(filepath.Join(containerDir, "console", "stopped.wait-status"), 9); err != nil {
			t.Fatal(err)
		}
		// The images of the dehydrated branches, and the repository
		// identity the restore from woken's named its filesystem by.
		for _, branch := range []string{"b-woken", "b-asleep"} {
			image := filepath.Join(containerDir, "memory", "dehydrated", ttcbundle.MemoryBranchKey(ttcbundle.BranchInfo{FilesystemBranch: branch}))
			if err := os.MkdirAll(image, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(image, "control.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		restored, err := json.Marshal(map[string]map[string]string{specutils.TTCRootfsUpperSource: {"path": upper, "restore_id": "0123456789abcdef0123456789abcdef", "copy_mode": string(ttcvolume.CopyModeFull)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(containerDir, "repository-map.json"), restored, 0600); err != nil {
			t.Fatal(err)
		}
		var operations familyOperations
		b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, operations: &operations}
		t.Cleanup(b.beginMaking("web", "mk", "mkp", "mkd", "mkr"))
		t.Cleanup(operations.beginRemoving("web", "rmg", &runtimeBackend{}))
		return b, runsc, containerDir
	}
	actions := func(runsc string) []string {
		data, err := os.ReadFile(runsc + ".log")
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(data))
	}
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	recorded := func(t *testing.T, b *runtimeBackend, container, branch string) ttcbundle.BranchInfo {
		info, err := b.containerStore().LoadContainer(container)
		if err != nil {
			t.Fatal(err)
		}
		recorded, err := persistentBranchInfo(info, branch)
		if err != nil {
			t.Fatal(err)
		}
		return recorded
	}

	t.Run("repairs", func(t *testing.T) {
		b, runsc, containerDir := fixture(t)
		complete, err := b.reconcileRuntimeBranchesWithRecords()
		if err != nil {
			t.Fatalf("reconcileRuntimeBranchesWithRecords: %v", err)
		}
		if complete {
			t.Error("reconciliation is complete while rising rehydrates")
		}
		want := strings.Fields("web pause dozing web resume held web rename m0 main web destroy-reclaim dup web rename new old web destroy-reclaim f4 web destroy-reclaim checkpoint-abc web destroy-reclaim nofs")
		if got := actions(runsc); !slices.Equal(got, want) {
			t.Errorf("runtime actions %q, want %q", got, want)
		}
		if exists(filepath.Join(containerDir, "console", "f4.log")) || exists(filepath.Join(containerDir, "memory", "active", ttcbundle.MemoryBranchKey(ttcbundle.BranchInfo{FilesystemBranch: "b-f4"}))) {
			t.Error("the destroyed fork's artifacts remain")
		}
		if !exists(filepath.Join(containerDir, "console", "main.log")) || !exists(filepath.Join(containerDir, "memory", "active", ttcbundle.MemoryBranchKey(ttcbundle.BranchInfo{FilesystemBranch: "main"}))) {
			t.Error("main's artifacts were removed")
		}
		for branch, want := range map[string]bool{"main": true, "b-old": true, "b-mk": true, "b-f4": false, "b-ck": false} {
			if got := exists(filepath.Join(containerDir, "rootfs-upper", "branches", branch+".json")); got != want {
				t.Errorf("filesystem branch %s exists=%v, want %v", branch, got, want)
			}
		}
		for branch, want := range map[string]string{"web@held": "running", "web@dozing": "paused", "web@mkd": "paused", "web@napping": "paused", "web@risen": "running", "web@woken": "paused", "web@asleep": "dehydrated", "web@shell": "dehydrated", "web@rising": "dehydrated", "cold@main": "dehydrated", "cold@b2": "running"} {
			container, id, _ := strings.Cut(branch, "@")
			if got := recorded(t, b, container, id); got.State != want {
				t.Errorf("%s recorded %s, want %s", branch, got.State, want)
			}
		}
		info, err := b.containerStore().LoadContainer("web")
		if err != nil {
			t.Fatal(err)
		}
		if got := recorded(t, b, "plain", "p1"); got.State != "running" {
			t.Errorf("plain@p1, of a family without repositories, recorded %s, want running", got.State)
		}
		for branch, want := range map[string]string{"removed": "", "unparked": "", "stopped": "running", "kept": "running", "mkr": "running", "rmg": "running", "gone": "exited"} {
			got := ""
			if recorded, err := persistentBranchInfo(info, branch); err == nil {
				got = recorded.State
			}
			if got != want {
				t.Errorf("web@%s recorded %q, want %q", branch, got, want)
			}
		}
		if exists(filepath.Join(containerDir, "console", "removed.log")) || exists(filepath.Join(containerDir, "memory", "active", ttcbundle.MemoryBranchKey(ttcbundle.BranchInfo{FilesystemBranch: "b-removed"}))) {
			t.Error("the finished removal's artifacts remain")
		}
		if !exists(filepath.Join(containerDir, "console", "stopped.wait-status")) {
			t.Error("the stopped branch's wait status was removed")
		}
		if got := recorded(t, b, "web", "risen"); got.StorageState != "local" {
			t.Errorf("rehydrated risen's storage state is %q, want local", got.StorageState)
		}
		if got := recorded(t, b, "web", "woken"); got.ControlRoot != "" {
			t.Errorf("rehydrated woken keeps its control state %q", got.ControlRoot)
		}
		for branch, want := range map[string]bool{"b-woken": false, "b-asleep": true} {
			image := filepath.Join(containerDir, "memory", "dehydrated", ttcbundle.MemoryBranchKey(ttcbundle.BranchInfo{FilesystemBranch: branch}))
			if got := exists(image); got != want {
				t.Errorf("dehydration image of %s exists=%v, want %v", branch, got, want)
			}
		}
		repository, err := ttcvolume.ReadRepositoryInfo(filepath.Join(containerDir, "rootfs-upper"))
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(containerDir, "repository-map.json"))
		if err != nil {
			t.Fatal(err)
		}
		var mappings map[string]struct {
			RestoreID string `json:"restore_id"`
		}
		if err := json.Unmarshal(data, &mappings); err != nil {
			t.Fatal(err)
		}
		if got := mappings[specutils.TTCRootfsUpperSource].RestoreID; got != repository.ID {
			t.Errorf("the root filesystem is restored as %q, want its own identity %q", got, repository.ID)
		}
	})
	t.Run("rehydration settles", func(t *testing.T) {
		b, runsc, _ := fixture(t)
		if complete, err := b.reconcileRuntimeBranchesWithRecords(); err != nil || complete {
			t.Fatalf("reconcileRuntimeBranchesWithRecords while rising rehydrates: complete %v, error %v", complete, err)
		}
		if err := os.WriteFile(runsc+".settled", nil, 0600); err != nil {
			t.Fatal(err)
		}
		if complete, err := b.reconcileRuntimeBranchesWithRecords(); err != nil || !complete {
			t.Fatalf("reconcileRuntimeBranchesWithRecords once rising rehydrated: complete %v, error %v", complete, err)
		}
		if got := recorded(t, b, "web", "rising"); got.State != "running" {
			t.Errorf("rising recorded %s once rehydrated, want running", got.State)
		}
	})
	t.Run("busy family", func(t *testing.T) {
		b, runsc, _ := fixture(t)
		if err := b.operations.begin(&familyOperation{id: "web", name: "web", longOperation: longOperation{branch: "main", state: "checkpointing", shown: true}}); err != nil {
			t.Fatal(err)
		}
		complete, err := b.reconcileRuntimeBranchesWithRecords()
		if err != nil {
			t.Fatalf("reconcileRuntimeBranchesWithRecords: %v", err)
		}
		if complete {
			t.Error("reconciliation is complete while a long operation works")
		}
		if got := actions(runsc); len(got) != 0 {
			t.Errorf("runtime actions %q on a family a long operation works on", got)
		}
		if got := recorded(t, b, "web", "risen"); got.State != "dehydrated" {
			t.Errorf("risen recorded %s in a family a long operation works on", got.State)
		}
	})
	t.Run("cluster node", func(t *testing.T) {
		b, runsc, _ := fixture(t)
		b.nodeID = "n1"
		complete, err := b.reconcileRuntimeBranchesWithRecords()
		if err != nil || !complete {
			t.Fatalf("reconcileRuntimeBranchesWithRecords: complete %v, error %v", complete, err)
		}
		if got := actions(runsc); len(got) != 0 {
			t.Errorf("runtime actions %q on a cluster node", got)
		}
		if got := recorded(t, b, "web", "risen"); got.State != "dehydrated" {
			t.Errorf("risen recorded %s on a cluster node", got.State)
		}
	})
}

// A commit paused its branch as a user's pause does, recording it paused, and
// ttcd killed before the commit resumed it left the branch paused for good.
// The commit's pause is the Sentry's alone: the record keeps the branch
// running throughout, and reconciliation resumes the branch if need be.
func TestCommitPausesTheSentryAlone(t *testing.T) {
	dir := t.TempDir()
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	runsc := filepath.Join(dir, "runsc")
	script := strings.ReplaceAll(`#!/bin/sh
case "$3 $5" in
"list "*)
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$PPID"
	;;
"timetravel branches")
	printf '[{"ID":"main","FilesystemBranch":"main","State":"running"}]\n'
	;;
"timetravel pause"|"timetravel resume")
	state=running
	if grep -qs '"paused"' 'RECORD'/container.json 'RECORD'/container.journal; then
		state=paused
	fi
	echo "$5 $6 recorded-$state" >> "$0.log"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`, "RECORD", containerDir)
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: bundleDir, State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: "main", FilesystemBranch: "main", State: "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, operations: &operations}
	// The fixture has no base image to commit onto: the commit fails once
	// the branch was paused.
	if _, err := b.commit(selector{container: "web", branch: "main"}, "example/web:1", imageCommitOptions{Pause: true}); err == nil || strings.Contains(err.Error(), "branch") {
		t.Errorf("commit error %v, want one of its base image", err)
	}
	data, err := os.ReadFile(runsc + ".log")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "pause main recorded-running\nresume main recorded-running\n"; got != want {
		t.Errorf("runtime actions %q, want %q", got, want)
	}
	info, err := b.containerStore().LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if state := info.Branches[0].State; state != "running" {
		t.Errorf("recorded state %q after the commit, want running", state)
	}
}

// foldsCase returns whether the file system of dir takes two names that
// differ only in case for one, as macOS's does unless asked not to.
func foldsCase(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "case"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(dir, "CASE"))
	return err == nil
}

// A commit, or a stop of a paused branch, snapshots the branch's filesystems
// as branches of the family's repositories, and removes them once done: ttcd
// killed before that left them, and the space of what the branch changed
// since, until the family was removed. Reconciliation removes them, but a busy
// family's, and keeps a branch a record names whatever its name.
func TestReconcileTemporarySnapshots(t *testing.T) {
	dataRoot := t.TempDir()
	manager, err := ttcvolume.OpenManager(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	const (
		commit     = "commit-0123456789abcdef01234567"
		pausedStop = "paused-stop-89abcdef0123456789abcdef"
		recorded   = "commit-fedcba9876543210fedcba98"
		busy       = "commit-00112233445566778899aabb"
	)
	upper := func(family string) string {
		return filepath.Join(dataRoot, "containers", family, "rootfs-upper")
	}
	// A name of a commit's snapshot but in capitals is not one, unless the
	// file system takes it for the snapshot's.
	web := []string{commit, pausedStop, recorded, "commit-latest", "commit-abcdef", "b-old"}
	webKept := []string{"b-old", "commit-abcdef", recorded, "commit-latest", ttcvolume.MainBranch}
	if !foldsCase(t, t.TempDir()) {
		web = append(web, "commit-0123456789ABCDEF01234567")
		webKept = append(webKept, "commit-0123456789ABCDEF01234567")
	}
	for _, family := range []struct {
		id        string
		snapshots []string
		branches  []ttcbundle.BranchInfo
	}{
		{id: "web", snapshots: web, branches: []ttcbundle.BranchInfo{
			{ID: "main", FilesystemBranch: "main", State: "running"},
			{ID: "old", FilesystemBranch: "b-old", State: "running"},
			{ID: "kept", FilesystemBranch: recorded, State: "exited"},
		}},
		{id: "busy", snapshots: []string{busy}, branches: []ttcbundle.BranchInfo{
			{ID: "main", FilesystemBranch: "main", State: "running"},
		}},
	} {
		containerDir := filepath.Join(dataRoot, "containers", family.id)
		if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
			t.Fatal(err)
		}
		repository, err := manager.CreatePrivate(upper(family.id), "rootfs-upper")
		if err != nil {
			t.Fatal(err)
		}
		for _, branch := range family.snapshots {
			if err := repository.Fork(ttcvolume.MainBranch, branch); err != nil {
				t.Fatal(err)
			}
		}
		if family.id == "web" {
			// The commit's snapshot holds a file no other branch has, as of
			// a branch that changed the file after the snapshot.
			ino, err := repository.CreateRegular(commit, ttcvolume.RootInode, "changed", 0644, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := repository.WriteAt(commit, ino, bytes.Repeat([]byte{1}, 1<<20), 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := repository.Close(); err != nil {
			t.Fatal(err)
		}
		repositories, err := json.Marshal([]specutils.TTCVolumeRepository{{
			Source: specutils.TTCRootfsUpperSource, Path: upper(family.id), Branch: ttcvolume.MainBranch,
			CopyMode: string(ttcvolume.CopyModeFull), Private: true,
		}})
		if err != nil {
			t.Fatal(err)
		}
		config, err := json.Marshal(map[string]any{"annotations": map[string]string{specutils.AnnotationTTCVolumeRepositories: string(repositories)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), config, 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
			ID: family.id, Name: family.id, BundleDir: filepath.Join(containerDir, "bundle"), State: "running", Branches: family.branches,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var operations familyOperations
	b := &runtimeBackend{dataRoot: dataRoot, operations: &operations}
	if err := operations.begin(&familyOperation{id: "busy", name: "busy", longOperation: longOperation{branch: "main", state: "committing", shown: true}}); err != nil {
		t.Fatal(err)
	}
	// dataBytes is the size of the data of the repository at path.
	dataBytes := func(path string) int64 {
		var total int64
		if err := filepath.WalkDir(filepath.Join(path, "data"), func(_ string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			total += info.Size()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return total
	}
	before := dataBytes(upper("web"))
	if err := b.reconcileTemporarySnapshots(); err != nil {
		t.Fatalf("reconcileTemporarySnapshots: %v", err)
	}
	if after := dataBytes(upper("web")); after > before-1<<20 {
		t.Errorf("web's repository has %d bytes of data, %d before: the snapshot's file was not collected", after, before)
	}
	for family, want := range map[string][]string{
		"web":  webKept,
		"busy": {busy, ttcvolume.MainBranch},
	} {
		ids, err := ttcvolume.BranchIDs(upper(family))
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		slices.Sort(want)
		if !slices.Equal(ids, want) {
			t.Errorf("%s's repository has branches %q, want %q", family, ids, want)
		}
	}
}

func TestReconcileInterruptedStandaloneDehydrationCommitsCompleteCapture(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3" in
list)
	printf '[{"id":"web","pid":%s,"status":"stopped"}]\n' "$PPID"
	;;
timetravel)
	[ "$4" = "web" ] && [ "$5" = "branches" ] || exit 2
	printf '[{"ID":"main","State":"dehydrated"}]\n'
	;;
delete)
	touch "$0.deleted"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := ttcbundle.BranchInfo{
		ID: "main", FilesystemBranch: "main", State: "dehydrating",
		SnapshotID: 7, MemoryRoots: []string{"memory/7/root"}, MemoryRootObjects: []string{"object-7"},
		ControlRoot: "control/7", ControlRootObject: "control-object-7",
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: bundleDir, State: "dehydrating", Branches: []ttcbundle.BranchInfo{branch},
	}); err != nil {
		t.Fatal(err)
	}
	captureDir := memoryBranchDir(dataRoot, "web", "dehydrated", branch)
	if err := os.MkdirAll(captureDir, 0700); err != nil {
		t.Fatal(err)
	}
	// The image is of the record's snapshot.
	for name, data := range map[string]string{"control.json": `{"snapshot_id":7}` + "\n", "metadata.state": "complete\n"} {
		if err := os.WriteFile(filepath.Join(captureDir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}

	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	complete, err := b.reconcileInterruptedStandaloneLifecycles()
	if err != nil {
		t.Fatalf("reconcileInterruptedStandaloneLifecycles: %v", err)
	}
	if !complete {
		t.Fatal("completed capture was reported as still transitioning")
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Fatalf("process-free runtime shell was not deleted: %v", err)
	}
	stored, err := (ttcbundle.Store{Root: dataRoot}).LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Branches[0].State; got != "dehydrated" {
		t.Fatalf("persistent branch state=%q, want dehydrated", got)
	}
	for _, name := range []string{"control.json", "metadata.state"} {
		if _, err := os.Stat(filepath.Join(captureDir, name)); err != nil {
			t.Fatalf("complete dehydration image %q was removed: %v", name, err)
		}
	}
}

func TestSetCommandStdinDoesNotHoldWaitOpen(t *testing.T) {
	input, inputWriter := io.Pipe()
	command := exec.Command("/bin/sh", "-c", "exit 0")
	cleanup, err := setCommandStdin(command, input)
	if err != nil {
		t.Fatalf("setCommandStdin: %v", err)
	}
	defer cleanup()
	defer inputWriter.Close()
	defer input.Close()
	if _, ok := command.Stdin.(*os.File); !ok {
		t.Fatalf("command stdin type=%T, want *os.File", command.Stdin)
	}
	if err := command.Start(); err != nil {
		t.Fatalf("starting command: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("waiting for command: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("command Wait blocked on still-open daemon stdin")
	}
}

func TestListFamiliesMergesPersistentStateAndReconcilesStaleRunning(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte(`#!/bin/sh
if [ "$3" = "list" ]; then
	echo '[]'
	exit 0
fi
exit 2
`), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}

	dataRoot := filepath.Join(dir, "data")
	bundleDir := filepath.Join(dataRoot, "containers", "demo", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	createdAt := time.Date(2026, time.July, 17, 1, 2, 3, 0, time.UTC)
	if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", "demo", "container.json"), ttcbundle.ContainerInfo{
		Name:      "demo",
		Reference: "docker.io/library/alpine:3.20",
		Digest:    "sha256:abcd",
		BundleDir: bundleDir,
		State:     "created",
		CreatedAt: createdAt,
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}

	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatalf("listFamilies: %v", err)
	}
	if len(families) != 1 || families[0].ID != "demo" || families[0].State != "created" || families[0].Branches[0].State != "created" {
		t.Fatalf("listFamilies returned %+v", families)
	}

	if families[0].Image != "docker.io/library/alpine:3.20" || families[0].Digest != "sha256:abcd" || !families[0].CreatedAt.Equal(createdAt) || !families[0].Branches[0].CreatedAt.Equal(createdAt) {
		t.Errorf("persistent family metadata=%+v", families[0])
	}
	store := ttcbundle.Store{Root: dataRoot}
	if err := store.UpdateState("demo", "running", nil); err != nil {
		t.Fatalf("marking container running: %v", err)
	}
	consolePaths, err := store.BranchConsolePaths("demo", defaultBranchID)
	if err != nil {
		t.Fatalf("BranchConsolePaths: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(consolePaths.WaitStatus), 0700); err != nil {
		t.Fatalf("creating console directory: %v", err)
	}
	if err := os.WriteFile(consolePaths.WaitStatus, []byte("11\n"), 0600); err != nil {
		t.Fatalf("writing crash wait status: %v", err)
	}
	families, err = b.listFamilies()
	if err != nil {
		t.Fatalf("reconciling listFamilies: %v", err)
	}
	if len(families) != 1 || families[0].State != "exited" || families[0].Branches[0].State != "exited" {
		t.Fatalf("reconciled listFamilies returned %+v", families)
	}
	info, err := store.LoadContainer("demo")
	if families[0].Image == "" || !families[0].Branches[0].CreatedAt.Equal(createdAt) {
		t.Errorf("reconciliation lost persistent metadata: %+v", families[0])
	}
	if err != nil {
		t.Fatalf("loading reconciled metadata: %v", err)
	}
	if info.State != "exited" || info.ExitedAt == nil || info.ExitStatus == nil || *info.ExitStatus != 139 {
		t.Errorf("reconciled metadata = %+v, want exited with status 139 and timestamp", info)
	}
	inspected, err := b.inspect("demo")
	if err != nil {
		t.Fatalf("inspect after reconciliation: %v", err)
	}
	if inspected.State.Status != "exited" || inspected.State.ExitCode != 139 {
		t.Errorf("inspect after reconciliation = %+v, want exited with status 139", inspected.State)
	}
}

// A listing that runs without the lifecycle lock repairs nothing: the runtime
// it cannot find may be one that a long mutation is rebuilding.
func TestListFamiliesWithoutTheLockRepairsNothing(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte(`#!/bin/sh
if [ "$3" = "list" ]; then
	echo '[]'
	exit 0
fi
exit 2
`), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot := filepath.Join(dir, "data")
	bundleDir := filepath.Join(dataRoot, "containers", "demo", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatalf("creating bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", "demo", "container.json"), ttcbundle.ContainerInfo{
		Name: "demo", Reference: "docker.io/library/alpine:3.20", Digest: "sha256:abcd", BundleDir: bundleDir,
		State: "running", CreatedAt: time.Date(2026, time.July, 17, 1, 2, 3, 0, time.UTC),
	}); err != nil {
		t.Fatalf("writing metadata: %v", err)
	}
	store := ttcbundle.Store{Root: dataRoot}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, inventoryReadOnly: true}
	if _, err := b.listFamilies(); err != nil {
		t.Fatalf("listFamilies: %v", err)
	}
	if info, err := store.LoadContainer("demo"); err != nil || info.State != "running" {
		t.Fatalf("a listing without the lock changed the record: state %q, err %v", info.State, err)
	}
	b.inventoryReadOnly = false
	if _, err := b.listFamilies(); err != nil {
		t.Fatalf("listFamilies: %v", err)
	}
	if info, err := store.LoadContainer("demo"); err != nil || info.State != "exited" {
		t.Fatalf("a listing with the lock did not reconcile the lost runtime: state %q, err %v", info.State, err)
	}
}

func TestListFamiliesIncludesRemotePlacementWithoutReconcilingIt(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(dir, "data")
	bundleDir := filepath.Join(dataRoot, "containers", "remote", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", "remote", "container.json"), ttcbundle.ContainerInfo{
		ID: "remote", Name: "remote", NodeID: "node-b", BundleDir: bundleDir,
		State: "running", CreatedAt: time.Now(),
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, NodeID: "node-b", State: "running", CreatedAt: time.Now()}},
	}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, nodeID: "node-a"}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 1 || families[0].ID != "remote" || families[0].NodeID != "node-b" || families[0].State != "running" {
		t.Fatalf("remote families=%+v", families)
	}
	stored, err := (ttcbundle.Store{Root: dataRoot}).LoadContainer("remote")
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != "running" {
		t.Fatalf("remote metadata was reconciled locally: %+v", stored)
	}
}

// A branch whose stop's publication unplaced its placement is listed with
// the exit status its record has, beside main, placed in the family's
// runtime on another node, or on this one, which finds that runtime lost:
// read without the unplaced placement, which names no physical container,
// the record's branch was dropped, and listed "Exited" without its status,
// or not at all.
func TestListFamiliesShowsTheExitOfAnUnplacedBranchBesideAPlacedOne(t *testing.T) {
	for _, mainNode := range []string{"node-b", "node-a"} {
		t.Run(mainNode, func(t *testing.T) {
			dir := t.TempDir()
			runsc := filepath.Join(dir, "runsc")
			if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
				t.Fatal(err)
			}
			dataRoot := filepath.Join(dir, "data")
			bundleDir := filepath.Join(dataRoot, "containers", "web", "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			status, exited := 3, time.Now().Add(-time.Minute).UTC()
			if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", "web", "container.json"), ttcbundle.ContainerInfo{
				ID: "web", Name: "web", NodeID: mainNode, BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
				Branches: []ttcbundle.BranchInfo{
					{ID: defaultBranchID, NodeID: mainNode, State: "running", CreatedAt: time.Now()},
					{ID: "y", ParentID: defaultBranchID, State: "exited", ExitStatus: &status, ExitedAt: &exited, CreatedAt: time.Now()},
				},
			}); err != nil {
				t.Fatal(err)
			}
			placements, err := cluster.OpenPlacementStore(filepath.Join(dataRoot, "cluster", "placements"))
			if err != nil {
				t.Fatal(err)
			}
			for _, placement := range []cluster.PlacementRecord{
				{FamilyID: "web", FamilyName: "web", BranchID: defaultBranchID, PhysicalContainer: "web", PhysicalBranch: defaultBranchID,
					OwnerNode: mainNode, OwnerIncarnation: "inc", State: cluster.PlacementRunning},
				{FamilyID: "web", FamilyName: "web", BranchID: "y", ParentBranch: defaultBranchID, State: cluster.PlacementUnplaced},
			} {
				if _, err := placements.Create(placement, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			b := &runtimeBackend{
				root: "/runtime", runsc: runsc, dataRoot: dataRoot, nodeID: "node-a",
				distributedSource: &distributedSourceRuntime{placements: placements},
			}
			families, err := b.listFamilies()
			if err != nil {
				t.Fatal(err)
			}
			if len(families) != 1 {
				t.Fatalf("families = %+v, want web", families)
			}
			for _, branch := range families[0].Branches {
				if branch.ID != "y" {
					continue
				}
				if branch.ExitStatus == nil || *branch.ExitStatus != status || branch.ExitedAt == nil || !branch.ExitedAt.Equal(exited) {
					t.Fatalf("web@y exit = %v at %v, want %d at %v", branch.ExitStatus, branch.ExitedAt, status, exited)
				}
				return
			}
			t.Fatalf("web@y is not listed: %+v", families[0].Branches)
		})
	}
}

// A family listed from its placements alone is named after one that names
// it, not after one a runtime of it, apart from it, named, whichever comes
// first.
func TestListFamiliesNamesAFamilyAfterAPlacementThatNamesIt(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(dir, "data")
	placements, err := cluster.OpenPlacementStore(filepath.Join(dataRoot, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, record := range []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "a", FamilyName: "fork-0123", PhysicalContainer: "fork-0123", PhysicalBranch: "a"},
		{FamilyID: "family", BranchID: "b", FamilyName: "fc", PhysicalContainer: "family", PhysicalBranch: "b"},
	} {
		record.OwnerNode, record.OwnerIncarnation, record.State = "node-b", "boot-b", cluster.PlacementRunning
		if _, err := placements.Create(record, now); err != nil {
			t.Fatal(err)
		}
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, nodeID: "node-a", distributedSource: &distributedSourceRuntime{placements: placements}}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 1 || families[0].Name != "fc" || len(families[0].Branches) != 2 {
		t.Fatalf("families=%+v, want fc with both branches", families)
	}
}

func TestListFamiliesHidesCompletedPhysicalMigrationRuntime(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	const physicalID = "fork-0123456789abcdef"
	script := `#!/bin/sh
if [ "$3" = "list" ]; then
	echo '[{"id":"` + physicalID + `","pid":2468,"status":"paused"}]'
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "` + physicalID + `" ] && [ "$5" = "branches" ]; then
	echo '[{"ID":"main","State":"paused"}]'
	exit 0
fi
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(dir, "data")
	bundleDir := filepath.Join(dataRoot, "containers", physicalID, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(dataRoot, "containers", physicalID, "container.json"), ttcbundle.ContainerInfo{
		ID: physicalID, Name: physicalID, BundleDir: bundleDir, State: "paused", CreatedAt: time.Now(),
		DistributedFamilyID: "logical-family", DistributedForkTransactionID: "completed-migration",
		Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, State: "paused", CreatedAt: time.Now()}},
	}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, nodeID: "node-a"}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 0 {
		t.Fatalf("completed physical migration runtime leaked into inventory: %+v", families)
	}
}

func TestVisiblePhysicalRuntimeBranchesHidesSparseProviders(t *testing.T) {
	branches := []Branch{
		{ID: "main", State: "paused"},
		{ID: "migration-current", State: "running"},
		{ID: "migration-provisional", State: "paused"},
	}
	placements := []cluster.PlacementRecord{{
		FamilyID: "logical-family", BranchID: "main",
		PhysicalContainer: "physical-family", PhysicalBranch: "migration-current",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}}
	visible := visiblePhysicalRuntimeBranches(branches, placements, "physical-family")
	if len(visible) != 1 || visible[0].ID != "main" || visible[0].State != "running" {
		t.Fatalf("visible physical branches = %+v, want only logical main", visible)
	}
}

func TestBranchesInPlacementSnapshotDropsRenamedMetadata(t *testing.T) {
	branches := []Branch{
		{ID: "main", State: "running"},
		{ID: "old-name", State: "running"},
		{ID: "new-name", State: "running"},
	}
	placements := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main"},
		{FamilyID: "family", BranchID: "new-name"},
	}
	got := branchesInPlacementSnapshot(branches, placements)
	if len(got) != 2 || got[0].ID != "main" || got[1].ID != "new-name" {
		t.Fatalf("filtered branches=%+v, want main and new-name", got)
	}
}

func TestProjectContainerAuthorityReplacesStaleSummary(t *testing.T) {
	container := ttcbundle.ContainerInfo{NodeID: "old-node", State: "paused"}
	family := Family{NodeID: "new-node", State: "running"}
	projectContainerAuthority(&container, &family)
	if container.NodeID != "new-node" || container.State != "running" {
		t.Fatalf("projected container = %+v, want authoritative node and state", container)
	}
	projectContainerAuthority(&container, nil)
	if container.NodeID != "new-node" || container.State != "running" {
		t.Fatalf("nil family changed container = %+v", container)
	}
}

// A branch that no node holds is unplaced, whether it was dehydrated or
// exited, and one whose node is offline is unavailable: inspect's record of
// each says which, as ps does.
func TestProjectContainerAuthorityShowsBranchLifecycles(t *testing.T) {
	infos := []ttcbundle.BranchInfo{
		{ID: "main", State: "dehydrated"},
		{ID: "gone", ParentID: "main", State: "exited"},
		{ID: "away", ParentID: "main", State: "running"},
	}
	placements := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", State: cluster.PlacementUnplaced},
		{FamilyID: "family", BranchID: "gone", ParentBranch: "main", State: cluster.PlacementUnplaced},
		{FamilyID: "family", BranchID: "away", ParentBranch: "main", OwnerNode: "node-b", State: cluster.PlacementRunning},
	}
	offline := map[string]bool{"node-b": true}
	container := ttcbundle.ContainerInfo{ID: "family", Branches: logicalPersistentBranchInfos(infos, placements, offline, "family", nil)}
	family := Family{ID: "family"}
	for i, lifecycle := range []string{"dehydrated", "exited", "running"} {
		authority := cluster.BranchAuthority{FamilyID: "family", BranchID: placements[i].BranchID, Lifecycle: lifecycle}
		family = mergeAuthoritativeBranch(family, authority, placements[i], true, offline, t.TempDir())
	}
	projectContainerAuthority(&container, &family)
	want := map[string]string{"main": "dehydrated", "gone": "exited", "away": "unavailable"}
	if len(container.Branches) != len(want) {
		t.Fatalf("inspected branches = %+v, want main, gone and away", container.Branches)
	}
	for _, branch := range container.Branches {
		if branch.State != want[branch.ID] {
			t.Errorf("inspect shows branch %s %q, want %q", branch.ID, branch.State, want[branch.ID])
		}
	}
}

func TestLogicalPersistentBranchInfosHidesMigrationNames(t *testing.T) {
	created := time.Unix(123, 456).UTC()
	infos := []ttcbundle.BranchInfo{
		{ID: "main", State: "running"},
		{
			ID: "fork-current", ParentID: "main", State: "running", DistributedMigration: true,
			DistributedForkTransactionID: "fork-current", DistributedGraphReferenceOperation: "graph-current",
		},
		{ID: "fork-retired", ParentID: "main", State: "paused", DistributedMigration: true},
	}
	placements := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main", OwnerNode: "node-a", State: cluster.PlacementRunning},
		{
			FamilyID: "family", BranchID: "test", PhysicalContainer: "family", PhysicalBranch: "fork-current",
			OwnerNode: "node-a", State: cluster.PlacementRunning, ParentBranch: "main", BranchCreatedAt: created, Quarantined: true,
		},
	}
	visible := logicalPersistentBranchInfos(infos, placements, nil, "family", nil)
	if len(visible) != 2 || visible[0].ID != "main" || visible[1].ID != "test" {
		t.Fatalf("logical persistent branches = %+v, want main and test", visible)
	}
	if visible[1].DistributedMigration || visible[1].DistributedForkTransactionID != "" || visible[1].DistributedGraphReferenceOperation != "" {
		t.Fatalf("logical branch leaked private migration metadata: %+v", visible[1])
	}
	if visible[1].NodeID != "node-a" || !visible[1].CreatedAt.Equal(created) || !visible[1].Quarantined {
		t.Fatalf("logical branch lost placement metadata: %+v", visible[1])
	}
}

func TestLogicalPersistentBranchInfosUsesAuthorityNames(t *testing.T) {
	infos := []ttcbundle.BranchInfo{
		{ID: "main", State: "running"},
		{ID: "old-name", ParentID: "main", State: "running"},
	}
	placements := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main", OwnerNode: "node-a", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "new-name", PhysicalContainer: "remote-physical", PhysicalBranch: "private", OwnerNode: "node-b", ParentBranch: "main", State: cluster.PlacementRunning},
	}
	got := logicalPersistentBranchInfos(infos, placements, nil, "family", nil)
	if len(got) != 2 || got[0].ID != "main" || got[1].ID != "new-name" {
		t.Fatalf("logical infos=%+v, want main and new-name", got)
	}
	if got[1].NodeID != "node-b" || got[1].ParentID != "main" || got[1].State != "running" {
		t.Fatalf("synthesized renamed branch=%+v", got[1])
	}
}

// A running or paused branch whose node is offline is neither: it is
// unavailable until the node returns, or its removal gives the branch up.
func TestLogicalPersistentBranchInfosShowsOfflineOwnersUnavailable(t *testing.T) {
	infos := []ttcbundle.BranchInfo{
		{ID: "main", State: "running"},
		{ID: "held", ParentID: "main", State: "paused"},
		{ID: "gone", ParentID: "main", State: "exited"},
	}
	placements := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main", OwnerNode: "node-b", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "held", PhysicalContainer: "family", PhysicalBranch: "held", OwnerNode: "node-b", ParentBranch: "main", State: cluster.PlacementPaused},
		{FamilyID: "family", BranchID: "gone", PhysicalContainer: "family", PhysicalBranch: "gone", OwnerNode: "node-b", ParentBranch: "main", State: cluster.PlacementCorrupted},
	}
	got := logicalPersistentBranchInfos(infos, placements, map[string]bool{"node-b": true}, "family", nil)
	want := map[string]string{"main": "unavailable", "held": "unavailable", "gone": string(cluster.PlacementCorrupted)}
	for _, info := range got {
		if info.State != want[info.ID] {
			t.Errorf("branch %s is %q, want %q", info.ID, info.State, want[info.ID])
		}
	}
	for _, info := range logicalPersistentBranchInfos(infos, placements, nil, "family", nil) {
		if info.ID == "main" && info.State != string(cluster.PlacementRunning) {
			t.Errorf("with its node online, main is %q, want running", info.State)
		}
	}
}

func TestMergeAuthoritativeBranchSynthesizesColdMigratedBranch(t *testing.T) {
	created := time.Unix(123, 456).UTC()
	family := Family{ID: "family", Branches: []Branch{{ID: "main", State: "running"}}}
	authority := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "worker", Generation: 4,
		PublicationID: "publication-worker", Lifecycle: "dehydrated",
		Roots: cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/worker.json"},
	}
	placement := cluster.PlacementRecord{
		FamilyID: "family", BranchID: "worker", ParentBranch: "main",
		BranchCreatedAt: created, State: cluster.PlacementUnplaced, Quarantined: true,
	}
	got := mergeAuthoritativeBranch(family, authority, placement, true, nil, "/shared")
	if len(got.Branches) != 2 || got.Branches[0].ID != "main" || got.Branches[1].ID != "worker" {
		t.Fatalf("merged family branches=%+v", got.Branches)
	}
	worker := got.Branches[1]
	if worker.State != "dehydrated" || worker.NodeID != "" || worker.ParentID != "main" || !worker.Quarantined ||
		worker.PublicationID != "publication-worker" || worker.StorageState != "shared" ||
		worker.StorageManifest != "/shared/snapshot-packs/manifests/worker.json" || !worker.CreatedAt.Equal(created) {
		t.Fatalf("synthesized worker=%+v", worker)
	}

	// Reapplying an authority snapshot updates the existing logical record and
	// must not manufacture a duplicate branch.
	authority.Lifecycle = "running"
	placement.State, placement.OwnerNode = cluster.PlacementRunning, "node-b"
	got = mergeAuthoritativeBranch(got, authority, placement, true, nil, "/shared")
	if len(got.Branches) != 2 || got.Branches[1].NodeID != "node-b" || got.Branches[1].State != "running" {
		t.Fatalf("updated family branches=%+v", got.Branches)
	}
}

// A running or paused branch of an offline node is listed unavailable until
// the node returns: the authority keeps its lifecycle, which listings showed,
// running, though no command could reach the branch.
func TestMergeAuthoritativeBranchShowsOfflineOwnersUnavailable(t *testing.T) {
	offline := map[string]bool{"node-b": true}
	for _, lifecycle := range []string{"running", "paused"} {
		authority := cluster.BranchAuthority{FamilyID: "family", BranchID: "main", Lifecycle: lifecycle}
		placement := cluster.PlacementRecord{FamilyID: "family", BranchID: "main", OwnerNode: "node-b", State: cluster.PlacementState(lifecycle)}
		got := mergeAuthoritativeBranch(Family{ID: "family"}, authority, placement, true, offline, "/shared")
		if state := got.Branches[0].State; state != "unavailable" {
			t.Errorf("%s branch of an offline node is listed %q, want unavailable", lifecycle, state)
		}
		if state := familyStateFromBranches(got.Branches); state != "unavailable" {
			t.Errorf("family of a %s branch of an offline node is %q, want unavailable", lifecycle, state)
		}
		got = mergeAuthoritativeBranch(Family{ID: "family"}, authority, placement, true, map[string]bool{"node-c": true}, "/shared")
		if state := got.Branches[0].State; state != lifecycle {
			t.Errorf("%s branch of an online node is listed %q", lifecycle, state)
		}
	}
	// A branch that no node holds keeps its lifecycle.
	authority := cluster.BranchAuthority{FamilyID: "family", BranchID: "main", Lifecycle: "dehydrated"}
	placement := cluster.PlacementRecord{FamilyID: "family", BranchID: "main", State: cluster.PlacementUnplaced}
	if got := mergeAuthoritativeBranch(Family{ID: "family"}, authority, placement, true, offline, "/shared"); got.Branches[0].State != "dehydrated" {
		t.Errorf("unplaced branch is listed %q, want dehydrated", got.Branches[0].State)
	}
	// A family with a branch that runs is running.
	if state := familyStateFromBranches([]Branch{{ID: "main", State: "unavailable"}, {ID: "b", State: "running"}}); state != "running" {
		t.Errorf("family with a running branch is %q, want running", state)
	}
}

// offlineNodeBackend lists a branch of an offline node, and refuses each
// command of it, as a cluster's daemon does.
type offlineNodeBackend struct {
	*fakeBackend
}

var errNodeOffline = errors.New(`cluster target node "n3" is offline or its lease has expired`)

func (b *offlineNodeBackend) prepareStop(selector) error { return errNodeOffline }
func (b *offlineNodeBackend) pause(selector) error       { return errNodeOffline }
func (b *offlineNodeBackend) resume(selector) error      { return errNodeOffline }
func (b *offlineNodeBackend) dehydrate(selector) error   { return errNodeOffline }
func (b *offlineNodeBackend) rehydrate(selector) error   { return errNodeOffline }

// A command of an unavailable branch is tried, as it was while the branch was
// listed running or paused: its node's absence refuses it, and says why,
// rather than its state.
func TestCommandsTryAnUnavailableBranch(t *testing.T) {
	for _, args := range [][]string{{"stop", "web@main"}, {"stop", "web"}, {"pause", "web"}, {"resume", "web"}, {"dehydrate", "web@main"}, {"restart", "web"}} {
		b := &offlineNodeBackend{&fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
			{Metadata: Branch{ID: "main", State: "unavailable"}},
		}}}}}
		var stdout, stderr bytes.Buffer
		if status := runCommand(args, &stdout, &stderr, b); status == 0 || !strings.Contains(stderr.String(), "is offline") {
			t.Errorf("%v: status=%d stderr=%q, want its node's refusal", args, status, stderr.String())
		}
	}
}

// A pause, resume, dehydration or rehydration that failed said "updating
// web@main: ...", whichever it was. Each names its operation, as a commit
// does.
func TestLifecycleFailuresNameTheirOperation(t *testing.T) {
	for _, test := range []struct {
		args  []string
		state string
		want  string
	}{
		{[]string{"pause", "web"}, "running", "pausing"},
		{[]string{"pause", "web@main"}, "running", "pausing"},
		{[]string{"resume", "web"}, "paused", "resuming"},
		{[]string{"resume", "web@main"}, "paused", "resuming"},
		{[]string{"dehydrate", "web"}, "running", "dehydrating"},
		{[]string{"dehydrate", "web@main"}, "paused", "dehydrating"},
		{[]string{"rehydrate", "web@main"}, "dehydrated", "rehydrating"},
	} {
		b := &offlineNodeBackend{&fakeBackend{inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
			{Metadata: Branch{ID: "main", State: test.state}},
		}}}}}
		var stdout, stderr bytes.Buffer
		want := "ttc: " + test.want + " web@main: " + errNodeOffline.Error()
		if status := runCommand(test.args, &stdout, &stderr, b); status == 0 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%v: status=%d stderr=%q, want %q", test.args, status, stderr.String(), want)
		}
	}
}

func TestAllBranchesColdOnNodeIgnoresRemoteRunningPeers(t *testing.T) {
	info := ttcbundle.ContainerInfo{
		NodeID: "node-a",
		Branches: []ttcbundle.BranchInfo{
			{ID: "local", NodeID: "node-a", State: "dehydrated"},
			{ID: "remote", NodeID: "node-b", State: "running"},
		},
	}
	allCold, count := allBranchesColdOnNode(info, "node-a")
	if !allCold || count != 1 {
		t.Fatalf("allBranchesColdOnNode(node-a)=(%t,%d), want (true,1)", allCold, count)
	}
	allCold, count = allBranchesColdOnNode(info, "")
	if allCold || count != 2 {
		t.Fatalf("allBranchesColdOnNode(legacy)=(%t,%d), want (false,2)", allCold, count)
	}
}

// A standalone dehydration stays resident only while a sibling on the node is
// live; a clustered one never does, because other nodes find dehydrated
// branches only through what was published.
func TestDehydrationStaysResidentOnlyBesideALiveSibling(t *testing.T) {
	family := func(states ...string) ttcbundle.ContainerInfo {
		info := ttcbundle.ContainerInfo{ID: "family"}
		for i, state := range states {
			info.Branches = append(info.Branches, ttcbundle.BranchInfo{ID: "b" + strconv.Itoa(i), State: state})
		}
		return info
	}
	standalone := &runtimeBackend{dataRoot: t.TempDir()}
	for _, tc := range []struct {
		states []string
		want   bool
	}{
		{[]string{"dehydrating", "running"}, true},
		{[]string{"dehydrating", "paused", "dehydrated"}, true},
		{[]string{"dehydrating", "restarting"}, true},
		{[]string{"dehydrating", "exited", "dehydrated", "created"}, false},
		{[]string{"dehydrating", "dehydrating"}, false},
		{[]string{"dehydrating"}, false},
	} {
		if got := standalone.dehydrationMayStayResident(family(tc.states...), "b0"); got != tc.want {
			t.Errorf("siblings %v: resident=%t, want %t", tc.states[1:], got, tc.want)
		}
	}
	clustered := &runtimeBackend{dataRoot: t.TempDir(), publicationQueue: &ttcstorage.Queue{}}
	if clustered.dehydrationMayStayResident(family("dehydrating", "running"), "b0") {
		t.Error("a clustered dehydration stayed resident")
	}
	noDataRoot := &runtimeBackend{}
	if noDataRoot.dehydrationMayStayResident(family("dehydrating", "running"), "b0") {
		t.Error("a dehydration without a data root stayed resident")
	}
	elsewhere := ttcbundle.ContainerInfo{ID: "family", Branches: []ttcbundle.BranchInfo{
		{ID: "b0", NodeID: "node-a", State: "dehydrating"},
		{ID: "b1", NodeID: "node-b", State: "running"},
	}}
	onNode := &runtimeBackend{dataRoot: t.TempDir(), nodeID: "node-a"}
	if onNode.dehydrationMayStayResident(elsewhere, "b0") {
		t.Error("a live sibling on another node kept a dehydration resident")
	}
}

// A resident capture is in the runtime, so a family holding one needs it.
func TestResidentDehydrationRequiresItsRuntime(t *testing.T) {
	info := ttcbundle.ContainerInfo{Branches: []ttcbundle.BranchInfo{
		{ID: "main", State: "exited"},
		{ID: "fork", State: "dehydrated", StorageState: ttcbundle.StorageResident},
	}}
	if !persistentFamilyRequiredRuntime(info, "") {
		t.Error("a family with a resident dehydration did not require its runtime")
	}
	info.Branches[1].StorageState = "local"
	if persistentFamilyRequiredRuntime(info, "") {
		t.Error("a family with only durable and exited branches required its runtime")
	}
}

func TestListFamiliesReconcilesDeadListedSandbox(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
if [ "$3" = "list" ]; then
	if [ "$(cat "$0.mode")" = "live" ]; then
		pid=$PPID
	else
		pid=2147483647
	fi
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$pid"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	echo 'connecting to control server: connection refused' >&2
	exit 128
fi
if [ "$3" = "delete" ] && [ "$4" = "--force" ] && [ "$5" = "web" ]; then
	touch "$0.deleted"
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	if err := os.WriteFile(runsc+".mode", []byte("live\n"), 0600); err != nil {
		t.Fatal(err)
	}

	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Now().UTC()
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: bundleDir, State: "running", CreatedAt: createdAt,
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", State: "exited", CreatedAt: createdAt},
			{ID: "test", ParentID: "main", State: "running", CreatedAt: createdAt},
		},
	}); err != nil {
		t.Fatal(err)
	}
	store := ttcbundle.Store{Root: dataRoot}
	consolePaths, err := store.BranchConsolePaths("web", defaultBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(consolePaths.WaitStatus), 0700); err != nil {
		t.Fatal(err)
	}
	// This belongs to main's earlier exit and must not be attributed to test.
	if err := os.WriteFile(consolePaths.WaitStatus, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}

	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	if _, err := b.listFamilies(); err != nil {
		t.Fatalf("listFamilies with live Sentry: %v", err)
	}
	info, err := store.LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != "running" || info.Branches[1].State != "running" {
		t.Fatalf("transient RPC failure reconciled a live Sentry: %+v", info)
	}

	if err := os.WriteFile(runsc+".mode", []byte("stale\n"), 0600); err != nil {
		t.Fatal(err)
	}
	families, err := b.listFamilies()
	if err != nil {
		t.Fatalf("listFamilies with dead Sentry: %v", err)
	}
	if len(families) != 1 || families[0].State != "exited" || families[0].SandboxPID != 0 || families[0].Error == "" {
		t.Fatalf("dead listed sandbox was not reconciled: %+v", families)
	}
	info, err = store.LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != "exited" || info.ExitStatus != nil {
		t.Fatalf("reconciled metadata=%+v, want exited with unknown status", info)
	}
	for _, branch := range info.Branches {
		if branch.State != "exited" {
			t.Errorf("branch %q state=%q, want exited", branch.ID, branch.State)
		}
	}
	if err := b.removeStoppedRuntime("web", false); err != nil {
		t.Fatalf("removeStoppedRuntime(stale): %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Errorf("stale runtime was not deleted before restart: %v", err)
	}
}

type signalCall struct {
	target selector
	signal int
	all    bool
}

type startCall struct {
	target      selector
	detach      bool
	interactive bool
}

type fakeBackend struct {
	configs             map[string]familyConfig
	configCalls         [][]string
	loadedBytes         int
	localDurable        bool
	loadedPlatform      string
	savedIdentifiers    []string
	savedPlatform       string
	mu                  sync.Mutex
	families            []Family
	processTarget       selector
	processList         []ProcessInfo
	ttyTarget           selector
	ttySession          string
	ttyObservation      kernel.InternalConsoleObservation
	rootfsSizes         map[selector]uint64
	diffChanges         []BranchPathChange
	resourceStatsTarget selector
	resourceStatsResult FamilyResourceStats
	sizeCalls           []selector
	sizeErr             error
	err                 error
	killErr             error
	forkSource          selector
	forkDestination     string
	forkDestinations    []string
	forkPaused          bool
	migrateTarget       selector
	migrateNode         string
	publishedTarget     selector
	publishedBinding    ttcbundle.PortBinding
	portListContainer   string
	portList            []ttcbundle.PortBinding
	portBranchErr       error
	portBranchChecked   []selector
	unpublishedTarget   selector
	unpublishedBinding  ttcbundle.PortBinding
	paused              selector
	resumed             selector
	quarantineTarget    selector
	quarantineEnabled   bool
	preparedStop        selector
	preparedStops       []selector
	preparedPausedStops []selector
	discarded           selector
	discards            []selector
	dehydratedTargets   []selector
	rehydratedTargets   []selector
	destroyed           selector
	destroyForce        bool
	signals             []signalCall
	waited              selector
	waitCalls           []selector
	waitStatus          uint32
	waitStatuses        map[selector]uint32
	waitRelease         chan struct{}
	pullReference       string
	pullPlatform        string
	pullInfo            ttcimages.Info
	imageList           []ImageInfo
	imageInspectID      string
	imageInspectInfo    ImageInspectInfo
	imageRemoveID       string
	imageRemoveForce    bool
	imageTagSource      string
	imageTagTarget      string
	imageRemoveResult   ImageRemoveResult
	commitTarget        selector
	commitReference     string
	commitOptions       imageCommitOptions
	commitInfo          ttcimages.Info
	runRequest          runRequest
	containerID         string
	runStatus           int
	created             bool
	started             selector
	startCalls          []startCall
	startDetach         bool
	startInteractive    bool
	attached            attachRequest
	logsTarget          selector
	logsOptions         logsOptions
	inspectInfo         InspectInfo
	pausedAll           []selector
	resumedAll          []selector
	removed             string
	removeForce         bool
	removeVolumes       bool
	execRequest         execRequest
	execStatus          int
	execSessionList     []runscExecSession
	execControlTarget   selector
	execControlID       string
	execControlSignal   int
	copyStdin           io.Reader
	copyExportTarget    selector
	copyExportPath      string
	copyExportFollow    bool
	copyExportSparse    bool
	copyExportData      []byte
	copyImportTarget    selector
	copyImportPath      string
	copyImportArchive   bool
	copyImportRaw       bool
	copyImportData      []byte
	checkpointRequest   checkpointRequest
	restoreSource       string
	restoreName         string
	renamed             []string
}

func (b *fakeBackend) localStorageIsDurable() bool { return b.localDurable }

func (b *fakeBackend) migrate(target selector, node string) error {
	b.migrateTarget = target
	b.migrateNode = node
	return b.err
}

func (b *fakeBackend) resourceStats(target selector) (FamilyResourceStats, error) {
	b.resourceStatsTarget = target
	return b.resourceStatsResult, b.err
}

func (b *fakeBackend) resultID(request runRequest) string {
	if b.containerID != "" {
		return b.containerID
	}
	return request.name
}

func (b *fakeBackend) create(request runRequest) (string, error) {
	b.runRequest = request
	b.created = true
	return b.resultID(request), b.err
}

func (b *fakeBackend) run(request runRequest) (containerRunResult, error) {
	b.runRequest = request
	return containerRunResult{ID: b.resultID(request), Status: b.runStatus}, b.err
}

func (b *fakeBackend) start(target selector, detach, interactive bool) (int, error) {
	b.startCalls = append(b.startCalls, startCall{target: target, detach: detach, interactive: interactive})
	b.started = target
	b.startDetach = detach
	b.startInteractive = interactive
	return b.runStatus, b.err
}

func (b *fakeBackend) attach(request attachRequest) (uint32, error) {
	b.attached = request
	b.attached.detachKeys = append([]byte(nil), request.detachKeys...)
	return b.waitStatus, b.err
}

func (b *fakeBackend) logs(target selector, options logsOptions) error {
	b.logsTarget = target
	b.logsOptions = options
	return b.err
}

func (b *fakeBackend) exec(request execRequest) (int, error) {
	b.execRequest = request
	return b.execStatus, b.err
}

func (b *fakeBackend) execSessions(target selector) ([]runscExecSession, error) {
	b.execControlTarget = target
	return append([]runscExecSession(nil), b.execSessionList...), b.err
}

func (b *fakeBackend) waitExecSession(target selector, execID string) (uint32, error) {
	b.execControlTarget = target
	b.execControlID = execID
	return b.waitStatus, b.err
}

func (b *fakeBackend) signalExecSession(target selector, execID string, signal int) error {
	b.execControlTarget = target
	b.execControlID = execID
	b.execControlSignal = signal
	return b.err
}

func (b *fakeBackend) inspect(name string) (InspectInfo, error) {
	return b.inspectInfo, b.err
}

func (b *fakeBackend) remove(name string, force, volumes bool) error {
	b.removed = name
	b.removeForce = force
	b.removeVolumes = volumes
	return b.err
}

func (b *fakeBackend) loadImages(archive io.Reader, platform string) ([]ttcimages.Info, error) {
	if archive == nil {
		return nil, errors.New("no image archive on standard input")
	}
	data, err := io.ReadAll(archive)
	if err != nil {
		return nil, err
	}
	b.loadedBytes = len(data)
	b.loadedPlatform = platform
	return []ttcimages.Info{
		{Reference: "docker.io/library/one:latest", Digest: "sha256:one", Platform: platform},
		{Reference: "docker.io/library/two:test", Digest: "sha256:two", Platform: platform},
	}, nil
}

func (b *fakeBackend) saveImages(archive io.Writer, identifiers []string, platform string) error {
	b.savedIdentifiers = append([]string(nil), identifiers...)
	b.savedPlatform = platform
	_, err := archive.Write([]byte("image archive"))
	return err
}

func (b *fakeBackend) pull(reference, platform string, progress bool) (ttcimages.Info, error) {
	b.pullReference = reference
	b.pullPlatform = platform
	return b.pullInfo, b.err
}

func (b *fakeBackend) listImages() ([]ImageInfo, error) {
	return b.imageList, b.err
}

func (b *fakeBackend) inspectImage(identifier string) (ImageInspectInfo, error) {
	b.imageInspectID = identifier
	return b.imageInspectInfo, b.err
}

func (b *fakeBackend) tagImage(source, target string) error {
	b.imageTagSource, b.imageTagTarget = source, target
	return b.err
}

func (b *fakeBackend) removeImage(identifier string, force bool) (ImageRemoveResult, error) {
	b.imageRemoveID = identifier
	b.imageRemoveForce = force
	return b.imageRemoveResult, b.err
}

func (b *fakeBackend) commit(target selector, reference string, options imageCommitOptions) (ttcimages.Info, error) {
	b.commitTarget = target
	b.commitReference = reference
	b.commitOptions = options
	b.commitOptions.Changes = append([]string(nil), options.Changes...)
	return b.commitInfo, b.err
}

func (b *fakeBackend) listFamilies() ([]Family, error) {
	return b.families, b.err
}

func (b *fakeBackend) familyConfigs(ids []string) map[string]familyConfig {
	b.configCalls = append(b.configCalls, ids)
	return b.configs
}

func (b *fakeBackend) processes(target selector) ([]ProcessInfo, error) {
	b.processTarget = target
	return b.processList, b.err
}

func (b *fakeBackend) consoleObservation(target selector, session string) (kernel.InternalConsoleObservation, error) {
	b.ttyTarget = target
	b.ttySession = session
	return b.ttyObservation, b.err
}

func (b *fakeBackend) watchConsole(target selector, session string, output io.Writer) error {
	b.ttyTarget = target
	b.ttySession = session
	if b.err != nil {
		return b.err
	}
	return json.NewEncoder(output).Encode(&b.ttyObservation)
}

func (b *fakeBackend) rootfsSize(target selector) (uint64, error) {
	b.sizeCalls = append(b.sizeCalls, target)
	if b.sizeErr != nil {
		return 0, b.sizeErr
	}
	return b.rootfsSizes[target], nil
}

func (b *fakeBackend) diff(target selector) ([]BranchPathChange, error) {
	b.processTarget = target
	return append([]BranchPathChange(nil), b.diffChanges...), b.err
}

func (b *fakeBackend) fork(source selector, destination string, paused bool) (Branch, error) {
	branches, err := b.forkMany(source, []string{destination}, paused, false)
	if err != nil {
		return Branch{}, err
	}
	return branches[0], nil
}

func (b *fakeBackend) forkMany(source selector, destinations []string, paused, quarantine bool) ([]Branch, error) {
	b.forkSource = source
	b.forkDestinations = append([]string(nil), destinations...)
	b.forkDestination = ""
	if len(destinations) != 0 {
		b.forkDestination = destinations[len(destinations)-1]
	}
	b.forkPaused = paused
	if b.err != nil {
		return nil, b.err
	}
	branches := make([]Branch, len(destinations))
	for i, destination := range destinations {
		branches[i] = Branch{ID: destination, ParentID: source.branch, State: "paused"}
	}
	return branches, nil
}

func (b *fakeBackend) publishPort(target selector, binding ttcbundle.PortBinding) error {
	b.publishedTarget = target
	b.publishedBinding = binding
	return b.err
}

func (b *fakeBackend) listPorts(container string) ([]ttcbundle.PortBinding, error) {
	b.portListContainer = container
	return append([]ttcbundle.PortBinding(nil), b.portList...), b.err
}

func (b *fakeBackend) portBranchExists(target selector) error {
	b.portBranchChecked = append(b.portBranchChecked, target)
	return b.portBranchErr
}

func (b *fakeBackend) unpublishPort(target selector, binding ttcbundle.PortBinding) error {
	b.unpublishedTarget = target
	b.unpublishedBinding = binding
	return b.err
}

func (b *fakeBackend) pause(target selector) error {
	b.paused = target
	b.pausedAll = append(b.pausedAll, target)
	return b.err
}

func (b *fakeBackend) resume(target selector) error {
	b.resumed = target
	b.resumedAll = append(b.resumedAll, target)
	return b.err
}

func (b *fakeBackend) setQuarantine(target selector, enabled bool) error {
	b.quarantineTarget = target
	b.quarantineEnabled = enabled
	return b.err
}

func (b *fakeBackend) renameBranch(target selector, name string) error {
	b.renamed = append(b.renamed, target.String()+"->"+name)
	return b.err
}

func (b *fakeBackend) prepareStop(target selector) error {
	b.preparedStop = target
	b.preparedStops = append(b.preparedStops, target)
	return b.err
}

func (b *fakeBackend) preparePausedStop(target selector) error {
	b.preparedPausedStops = append(b.preparedPausedStops, target)
	return b.err
}

func (b *fakeBackend) discard(target selector) error {
	b.discarded = target
	b.discards = append(b.discards, target)
	return b.err
}

func TestRuntimeFamilyExitedLoaderDoesNotDeleteLivePeers(t *testing.T) {
	family := Family{
		ID: "physical", State: "exited",
		Branches: []Branch{{ID: "loader", State: "exited"}, {ID: "peer", State: "running"}},
	}
	if present, only := runtimeFamilyBranchDisposition(family, "loader"); !present || only {
		t.Fatalf("loader disposition=(%t,%t), want present without whole-sandbox deletion", present, only)
	}
	if present, only := runtimeFamilyBranchDisposition(Family{Branches: []Branch{{ID: "last", State: "exited"}}}, "last"); !present || !only {
		t.Fatalf("final branch disposition=(%t,%t), want final sandbox deletion", present, only)
	}
}

func (b *fakeBackend) dehydrate(target selector) error {
	b.dehydratedTargets = append(b.dehydratedTargets, target)
	return b.err
}

func (b *fakeBackend) rehydrate(target selector) error {
	b.rehydratedTargets = append(b.rehydratedTargets, target)
	return b.err
}

func (b *fakeBackend) destroy(target selector, force bool) error {
	b.destroyed = target
	b.destroyForce = force
	return b.err
}

func (b *fakeBackend) signal(target selector, signal int, all bool) error {
	b.signals = append(b.signals, signalCall{target: target, signal: signal, all: all})
	if signal == 9 {
		if b.waitRelease != nil {
			// Waits end once any branch is killed; a stop of several kills
			// each that has not exited by then.
			select {
			case <-b.waitRelease:
			default:
				close(b.waitRelease)
			}
		}
		if b.killErr != nil {
			return b.killErr
		}
	}
	return b.err
}

func (b *fakeBackend) wait(target selector) (uint32, error) {
	b.mu.Lock()
	b.waited = target
	b.waitCalls = append(b.waitCalls, target)
	status := b.waitStatus
	if value, ok := b.waitStatuses[target]; ok {
		status = value
	}
	release := b.waitRelease
	err := b.err
	b.mu.Unlock()
	if release != nil {
		<-release
	}
	return status, err
}

func (b *fakeBackend) copyInput() io.Reader {
	return b.copyStdin
}

func (b *fakeBackend) exportContainerPath(target selector, source string, followLink, sparse bool, output io.Writer) error {
	b.copyExportTarget = target
	b.copyExportPath = source
	b.copyExportFollow = followLink
	b.copyExportSparse = sparse
	if _, err := output.Write(b.copyExportData); err != nil {
		return err
	}
	return b.err
}

func (b *fakeBackend) importContainerPath(target selector, destination string, preserveOwner, rawArchive bool, input io.Reader) error {
	b.copyImportTarget = target
	b.copyImportPath = destination
	b.copyImportArchive = preserveOwner
	b.copyImportRaw = rawArchive
	data, err := io.ReadAll(input)
	b.copyImportData = data
	if err != nil {
		return err
	}
	return b.err
}

func (b *fakeBackend) checkpoint(request checkpointRequest, output io.Writer) error {
	b.checkpointRequest = request
	if request.destination == "-" {
		_, _ = io.WriteString(output, "checkpoint-bytes")
	}
	return b.err
}

func (b *fakeBackend) restoreCheckpoint(source, name string) (string, error) {
	b.restoreSource = source
	b.restoreName = name
	return b.containerID, b.err
}

func TestCheckpointAndRestoreCommands(t *testing.T) {
	b := &fakeBackend{containerID: "restored-id"}
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"checkpoint", "--compression=none", "web@child", "/tmp/web.ttc"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("checkpoint status=%d, stderr=%q", status, stderr.String())
	}
	if b.checkpointRequest.target != (selector{container: "web", branch: "child"}) ||
		b.checkpointRequest.destination != "/tmp/web.ttc" ||
		b.checkpointRequest.compression != "none" {
		t.Fatalf("checkpoint request=%+v", b.checkpointRequest)
	}
	stdout.Reset()
	stderr.Reset()
	if status := runCommand([]string{"restore", "--name", "recovered", "/tmp/web.ttc"}, &stdout, &stderr, b); status != 0 {
		t.Fatalf("restore status=%d, stderr=%q", status, stderr.String())
	}
	if b.restoreSource != "/tmp/web.ttc" || b.restoreName != "recovered" {
		t.Fatalf("restore=(%q, %q)", b.restoreSource, b.restoreName)
	}
	if got := strings.TrimSpace(stdout.String()); got != "restored-id" {
		t.Fatalf("restore stdout=%q", got)
	}
}

func TestPrepareCheckpointClientIO(t *testing.T) {
	t.Run("checkpoint download", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "snapshot.ttc")
		args, input, output, finish, err := prepareCheckpointClientIO(
			[]string{"checkpoint", "--compression=none", "web@main", destination}, strings.NewReader("stdin"), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if args[len(args)-1] != "-" || input == nil || finish == nil {
			t.Fatalf("prepared checkpoint args=%q input=%v finish-nil=%t", args, input, finish == nil)
		}
		if _, err := io.WriteString(output, "checkpoint-bytes"); err != nil {
			t.Fatal(err)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(destination); err != nil || string(data) != "checkpoint-bytes" {
			t.Fatalf("checkpoint output=(%q, %v)", data, err)
		}
	})

	t.Run("restore upload", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "snapshot.ttc")
		if err := os.WriteFile(source, []byte("checkpoint-bytes"), 0600); err != nil {
			t.Fatal(err)
		}
		args, input, _, finish, err := prepareCheckpointClientIO(
			[]string{"restore", "--node", "node-b", "--name", "web", source}, strings.NewReader(""), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if args[len(args)-1] != "-" || finish == nil {
			t.Fatalf("prepared restore args=%q finish-nil=%t", args, finish == nil)
		}
		data, err := io.ReadAll(input)
		if err != nil || string(data) != "checkpoint-bytes" {
			t.Fatalf("restore input=(%q, %v)", data, err)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
	})
}

// A checkpoint captures a family's bind mounts but for its device mounts, the
// node's GPU drivers, which the restoring node provides: NVIDIA's are a
// gigabyte, each library at up to three paths.
func TestCheckpointLeavesOutTheNodesDrivers(t *testing.T) {
	internal, err := json.Marshal([]string{"/etc/hosts", "/usr/lib/x86_64-linux-gnu/libcuda.so.1", "/usr/lib/ttc-gfx/libvulkan_virtio.so"})
	if err != nil {
		t.Fatal(err)
	}
	spec := &specs.Spec{
		Annotations: map[string]string{ttcbundle.InternalMountsAnnotation: string(internal)},
		Mounts: []specs.Mount{
			{Destination: "/proc", Source: "proc", Type: "proc"},
			{Destination: "/etc/hosts", Source: "/root/containers/c/network/hosts", Type: "bind"},
			{Destination: "/usr/lib/x86_64-linux-gnu/libcuda.so.1", Source: "/usr/lib/x86_64-linux-gnu/libcuda.so.615.71.10", Type: "bind"},
			{Destination: "/data", Source: "/srv/data", Type: "bind"},
			{Destination: "/usr/lib/ttc-gfx/libvulkan_virtio.so", Source: "/opt/ttc/gfx-guest/x86_64/libvulkan_virtio.so", Type: "bind"},
		},
	}
	captured, err := checkpointedHostMounts(spec)
	if err != nil || !slices.Equal(captured, []int{1, 3}) {
		t.Fatalf("checkpointedHostMounts = %v, %v; want [1 3]", captured, err)
	}
}

func TestManagedVolumeMountParsing(t *testing.T) {
	request, err := parseMountRequests(
		[]string{"/anonymous", "named:/cache:ro,nocopy"},
		[]string{"type=volume,source=long,target=/long,readonly"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(request.managed) != 3 {
		t.Fatalf("managed volumes=%+v, want three", request.managed)
	}
	if got := request.managed[0]; !got.Anonymous || got.Destination != "/anonymous" {
		t.Errorf("anonymous short volume=%+v", got)
	}
	if got := request.managed[1]; got.Name != "named" || got.Destination != "/cache" || !got.Readonly || !got.NoCopy {
		t.Errorf("named short volume=%+v", got)
	}
	if got := request.managed[2]; got.Name != "long" || got.Destination != "/long" || !got.Readonly {
		t.Errorf("long volume=%+v", got)
	}
}

// inspect's state is the family's main branch's, as Docker's is its
// container's: its start, and, exited, its exit code and time. The family's
// start was the last of any branch's, and its exit its last branch's, or
// none while another branch ran: inspect gave exit code 0 of a main that
// exited with 3.
func TestInspectStateIsMains(t *testing.T) {
	at := func(seconds int) *time.Time {
		value := time.Date(2026, time.December, 24, 1, 0, seconds, 0, time.UTC)
		return &value
	}
	three, nine := 3, 9
	primary := ttcbundle.BranchInfo{ID: "main", State: "exited", ExitStatus: &three, ExitedAt: at(30), StartedAt: at(10)}
	running := ttcbundle.BranchInfo{ID: "y", State: "running", StartedAt: at(40)}
	exited := ttcbundle.BranchInfo{ID: "y", State: "exited", ExitStatus: &nine, ExitedAt: at(50), StartedAt: at(40)}
	for _, tc := range []struct {
		name      string
		container ttcbundle.ContainerInfo
		listed    bool
		want      InspectState
	}{
		{
			name:      "main exited, y running",
			container: ttcbundle.ContainerInfo{State: "running", StartedAt: at(40), Branches: []ttcbundle.BranchInfo{primary, running}},
			listed:    true,
			want:      InspectState{Status: "exited", ExitCode: 3, StartedAt: inspectTimestamp(at(10)), FinishedAt: inspectTimestamp(at(30))},
		},
		{
			name:      "all exited, y last, unlisted",
			container: ttcbundle.ContainerInfo{State: "exited", StartedAt: at(40), ExitStatus: &nine, ExitedAt: at(50), Branches: []ttcbundle.BranchInfo{primary, exited}},
			want:      InspectState{Status: "exited", ExitCode: 3, StartedAt: inspectTimestamp(at(10)), FinishedAt: inspectTimestamp(at(30))},
		},
		{
			// A record of an earlier build has the family's start alone.
			name: "main running, its start unrecorded",
			container: ttcbundle.ContainerInfo{State: "running", StartedAt: at(40), Branches: []ttcbundle.BranchInfo{
				{ID: "main", State: "running"}, running,
			}},
			listed: true,
			want:   InspectState{Status: "running", Running: true, StartedAt: inspectTimestamp(at(40)), FinishedAt: inspectTimestamp(nil)},
		},
	} {
		tc.container.ID, tc.container.Name = "web", "web"
		var family *Family
		if tc.listed {
			family = &Family{ID: "web", Name: "web", State: tc.container.State, StartedAt: tc.container.StartedAt, Branches: persistentBranches(tc.container.Branches)}
		}
		state := buildInspectInfo(tc.container, nil, family, "").State
		if state.Status != tc.want.Status || state.Running != tc.want.Running || state.ExitCode != tc.want.ExitCode ||
			state.StartedAt != tc.want.StartedAt || state.FinishedAt != tc.want.FinishedAt {
			t.Errorf("%s: state=%+v, want %+v", tc.name, state, tc.want)
		}
	}
}

func TestMergeBranchHistoryUsesPersistedReparenting(t *testing.T) {
	now := time.Now().UTC()
	rehydrated := now.Add(time.Minute)
	merged := mergeBranchHistory(
		[]Branch{{ID: "child", ParentID: "", Quarantined: true, State: "running", CreatedAt: now, StartedAt: &rehydrated, SnapshotID: 41, MemoryRoots: []string{"memory/41/root"}, MemoryRootObjects: []string{"0000000000000029-03-0000000000000001"}}},
		[]Branch{{ID: "child", ParentID: "removed-parent", State: "paused", CreatedAt: now}},
	)
	if len(merged) != 1 || merged[0].StartedAt == nil || !merged[0].StartedAt.Equal(rehydrated) {
		t.Fatalf("merged branch=%+v, want the recorded start", merged)
	}
	if len(merged) != 1 || merged[0].ParentID != "" || !merged[0].Quarantined || merged[0].State != "paused" ||
		merged[0].SnapshotID != 41 || !slices.Equal(merged[0].MemoryRoots, []string{"memory/41/root"}) || !slices.Equal(merged[0].MemoryRootObjects, []string{"0000000000000029-03-0000000000000001"}) {
		t.Fatalf("merged branch=%+v, want persisted parent and live state", merged)
	}
}

func TestClearConsoleIncarnationStatusPreservesLogs(t *testing.T) {
	dir := t.TempDir()
	paths := ttcbundle.ConsolePaths{
		Log: filepath.Join(dir, "main.log"), RetentionStats: filepath.Join(dir, "main.retention.json"),
		PID: filepath.Join(dir, "main.pid"), WaitStatus: filepath.Join(dir, "main.wait-status"),
	}
	for path, contents := range map[string]string{
		paths.Log: "old output\n", paths.RetentionStats: `{"evicted_bytes":1}`,
		paths.PID: "123\n", paths.WaitStatus: "15\n",
	} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := clearConsoleIncarnationStatus(paths); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.PID, paths.WaitStatus} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("terminal marker %q remains: %v", path, err)
		}
	}
	for _, path := range []string{paths.Log, paths.RetentionStats} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("durable log state %q was removed: %v", path, err)
		}
	}
}

func TestLocalGraphCaptureRejectsStaleSnapshot(t *testing.T) {
	dir := t.TempDir()
	control := `{"snapshot_id":8,"memory_roots":[{"name":"memory/8/root","root":"0000000000000008-03-0000000000000001"}]}`
	if err := os.WriteFile(filepath.Join(dir, "control.json"), []byte(control), 0600); err != nil {
		t.Fatal(err)
	}
	branch := ttcbundle.BranchInfo{SnapshotID: 8, MemoryRoots: []string{"memory/8/root"}, MemoryRootObjects: []string{"0000000000000008-03-0000000000000001"}}
	if !localGraphCaptureMatches(dir, branch) {
		t.Fatal("matching local graph capture was rejected")
	}
	branch.SnapshotID = 9
	if localGraphCaptureMatches(dir, branch) {
		t.Fatal("stale local graph capture was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "control.json"), []byte("not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	if localGraphCaptureMatches(dir, branch) {
		t.Fatal("malformed local graph capture was accepted")
	}
}

// A rehydration that cancels a dehydration's publication restores the
// branch from its capture here. The manifest the branch still names is an
// older publication's, its ancestor: the capture is current, and nothing is
// installed or refused from the manifest.
func TestLocalColdBranchKeepsItsCaptureOverAnAncestorManifest(t *testing.T) {
	dataRoot := t.TempDir()
	b := &runtimeBackend{dataRoot: dataRoot}
	info := ttcbundle.ContainerInfo{ID: "physical"}
	root := ttcsnapshot.ObjectID{Snapshot: 3, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	ancestor := coldBranchManifest{
		Version: 5, Container: "physical", Branch: "main", PublicationID: "publication-ancestor", Kind: "dehydrate",
		MemorySnapshot: 3, ControlRoot: ttcsnapshot.ObjectID{Snapshot: 3, Ordinal: 2, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
		InternalMounts: []cluster.InternalMountDescriptor{{Destination: "/etc/hostname", Contents: []byte("older\n"), Mode: 0644}},
		Filesystems: []coldFilesystemSnapshot{{Root: cluster.FilesystemRootDescriptor{
			Source: "rootfs-upper", RepositoryID: "0123456789abcdef0123456789abcdef",
			RestoreID: "0123456789abcdef0123456789abcdef",
			BranchID:  "main", Root: root.String(), NextInode: 2,
		}, Origins: []uint64{3}}},
	}
	manifestPath := filepath.Join(dataRoot, "cold", "manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(ancestor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	branch := ttcbundle.BranchInfo{
		ID: "main", FilesystemBranch: "main", State: "dehydrating", StorageState: "local", StorageManifest: manifestPath,
		SnapshotID: 8, MemoryRoots: []string{"memory/8/root"}, MemoryRootObjects: []string{"0000000000000008-03-0000000000000001"},
	}
	capture := existingMemoryBranchDir(b.activeDataRoot(), info.ID, "dehydrated", branch)
	if err := os.MkdirAll(capture, 0700); err != nil {
		t.Fatal(err)
	}
	control := `{"snapshot_id":8,"memory_roots":[{"name":"memory/8/root","root":"0000000000000008-03-0000000000000001"}]}`
	if err := os.WriteFile(filepath.Join(capture, "control.json"), []byte(control), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.ensureLocalColdBranch(info, branch); err != nil {
		t.Fatalf("restoring a canceled publication's capture: %v", err)
	}
	// Nor while the capture's own publication is under way, which the
	// record names, and the manifest not yet.
	branch.PublicationID, branch.StorageState = "publication-new", "publishing"
	if err := b.ensureLocalColdBranch(info, branch); err != nil {
		t.Fatalf("forking a branch whose publication is under way: %v", err)
	}
	// A shared branch's manifest is its state, and must be its publication's.
	branch.State, branch.StorageState = "dehydrated", "shared"
	if err := b.ensureLocalColdBranch(info, branch); err == nil || !strings.Contains(err.Error(), "publication-ancestor") {
		t.Fatalf("a shared branch whose manifest is another publication's = %v, want refused", err)
	}
}

func TestValidateGraphRootObjectsAllowsInheritedOrigin(t *testing.T) {
	if err := validateGraphRootObjects(9, []string{"memory/branch/main/resource-0000"}, []string{"0000000000000008-03-0000000000000001"}); err != nil {
		t.Fatalf("inherited immutable origin was rejected: %v", err)
	}
	for _, test := range []struct {
		name    string
		objects []string
	}{
		{name: "missing", objects: nil},
		{name: "wrong kind", objects: []string{"0000000000000008-02-0000000000000001"}},
		{name: "malformed", objects: []string{"not-an-object"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateGraphRootObjects(9, []string{"memory/branch/main/resource-0000"}, test.objects); err == nil {
				t.Fatal("invalid immutable root-object metadata was accepted")
			}
		})
	}
}

func TestSharedSnapshotNeverUsesReclaimedLocalObjectsAsAuthority(t *testing.T) {
	for _, state := range []ttcsnapshot.SnapshotState{ttcsnapshot.SnapshotSealedLocal, ttcsnapshot.SnapshotSealedVolatile} {
		if !localSnapshotObjectsAuthoritative(state) {
			t.Errorf("%s should use local authoritative objects", state)
		}
	}
	for _, state := range []ttcsnapshot.SnapshotState{ttcsnapshot.SnapshotWorking, ttcsnapshot.SnapshotShared} {
		if localSnapshotObjectsAuthoritative(state) {
			t.Errorf("%s must resolve through its provider/shared authority", state)
		}
	}
}

func TestGraphReferenceRootsPreserveLogicalSlots(t *testing.T) {
	bindings := []cluster.SnapshotRootBinding{
		{Slot: 7, Object: "000000000000002a-03-0000000000000001"},
		{Slot: 11, Object: "000000000000002a-03-0000000000000001"},
	}
	roots, err := graphReferenceRoots(42, "tx-reference", bindings)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 2 || roots["remote/42/tx-reference/00000007"] != roots["remote/42/tx-reference/0000000b"] {
		t.Fatalf("reference roots=%+v", roots)
	}
	if _, err := graphReferenceRoots(42, "tx-reference", append(bindings, bindings[0])); err == nil {
		t.Fatal("duplicate logical slot was accepted")
	}
	if _, err := graphReferenceRoots(42, "tx-reference", []cluster.SnapshotRootBinding{{Slot: 1, Object: "0000000000000029-03-0000000000000001"}}); err == nil {
		t.Fatal("root from another origin was accepted")
	}
}

func TestGroupGraphRootBindingsByInheritedOrigin(t *testing.T) {
	groups, err := groupGraphRootBindings([]string{
		"000000000000002a-03-0000000000000001",
		"0000000000000011-03-0000000000000009",
		"000000000000002a-03-0000000000000007",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("origin groups=%+v, want two", groups)
	}
	if got := groups[42]; len(got) != 2 || got[0].Slot != 0 || got[1].Slot != 2 {
		t.Fatalf("origin 42 bindings=%+v", got)
	}
	if got := groups[17]; len(got) != 1 || got[0].Slot != 1 {
		t.Fatalf("origin 17 bindings=%+v", got)
	}
	if _, err := groupGraphRootBindings([]string{"000000000000002a-01-0000000000000001"}); err == nil {
		t.Fatal("non-memory root was accepted")
	}
}

func TestCompletionScripts(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish"} {
		t.Run(shell, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if status := runCommand([]string{"completion", shell}, &stdout, &stderr, &fakeBackend{}); status != 0 {
				t.Fatalf("status=%d stderr=%q", status, stderr.String())
			}
			if !strings.Contains(stdout.String(), "command ttc") || !strings.Contains(stdout.String(), "_complete") {
				t.Errorf("completion script=%q does not invoke dynamic completion", stdout.String())
			}
		})
	}
}

func TestDynamicCompletionUsesTTCObjects(t *testing.T) {
	b := &fakeBackend{
		families: []Family{{Name: "demo", Branches: []Branch{
			{ID: "main", State: "running"}, {ID: "child", State: "paused"},
		}}},
		imageList:       []ImageInfo{{Reference: "docker.io/library/alpine:3.20", Digest: "sha256:abc"}},
		execSessionList: []runscExecSession{{ID: "exec-123", State: "running"}},
	}
	platformCompletions := runtimePlatformCompletions()
	tests := []struct {
		args    []string
		want    []string
		notWant string
	}{
		{args: []string{"_complete", "pa"}, want: []string{"pause"}},
		{args: []string{"_complete", "daemon", "start", ""}, want: []string{"--platform", "--unsafe-no-host-isolation"}},
		{args: []string{"_complete", "daemon", "start", "--platform", ""}, want: platformCompletions},
		{args: []string{"_complete", "unp"}, want: []string{"unpause"}},
		{args: []string{"_complete", "unpause", "demo@"}, want: []string{"demo@child", "demo@main"}, notWant: "demo@old"},
		{args: []string{"_complete", "pause", "demo@"}, want: []string{"demo@child", "demo@main"}, notWant: "demo@old"},
		{args: []string{"_complete", "cp", "demo@"}, want: []string{"demo@child", "demo@main"}, notWant: "demo@old"},
		{args: []string{"_complete", "rm", ""}, want: []string{"-f", "--force", "demo", "demo@child", "demo@main"}, notWant: "demo@old"},
		{args: []string{"_complete", "image", "inspect", "docker"}, want: []string{"docker.io/library/alpine:3.20"}},
		{args: []string{"_complete", "inspect", ""}, want: []string{"demo", "docker.io/library/alpine:3.20"}, notWant: "demo@main"},
		{args: []string{"_complete", "container", "inspect", ""}, want: []string{"demo"}, notWant: "docker.io/library/alpine:3.20"},
		{args: []string{"_complete", "exec", "wait", "demo@main", "exec-"}, want: []string{"exec-123"}},
	}
	for _, test := range tests {
		var stdout, stderr bytes.Buffer
		if status := runCommand(test.args, &stdout, &stderr, b); status != 0 {
			t.Fatalf("%v status=%d stderr=%q", test.args, status, stderr.String())
		}
		lines := strings.Fields(stdout.String())
		for _, want := range test.want {
			if !slices.Contains(lines, want) {
				t.Errorf("%v output=%q, want %q", test.args, stdout.String(), want)
			}
		}
		if test.notWant != "" && slices.Contains(lines, test.notWant) {
			t.Errorf("%v output=%q unexpectedly contains %q", test.args, stdout.String(), test.notWant)
		}
	}
	if b.execControlTarget != (selector{container: "demo", branch: "main"}) {
		t.Errorf("exec completion target=%+v", b.execControlTarget)
	}
}

func TestParseManagedCoWHostMount(t *testing.T) {
	mounts, err := parseHostMounts(
		[]string{"/host/a:/data:cow,immutable-source", "/host/c:/lazy:lazy_copy", "/host/d:/lazy2:rw,lazy-copy"},
		[]string{"type=bind,source=/host/b,target=/config,managed-cow=true,immutable-source", "type=bind,source=/host/e,target=/lazy3,lazy_copy"},
	)
	if err != nil {
		t.Fatalf("parseHostMounts: %v", err)
	}
	if len(mounts) != 5 {
		t.Fatalf("managed CoW host mounts=%+v", mounts)
	}
	for _, mount := range mounts {
		if !mount.ManagedCoW || mount.Readonly || mount.Direct || mount.Copy {
			t.Errorf("managed CoW host mount=%+v", mount)
		}
	}
	if !mounts[0].ImmutableSource || !mounts[3].ImmutableSource {
		t.Errorf("managed CoW host mounts=%+v, want immutable sources", mounts)
	}
	for _, value := range []string{"/host:/data:ro,cow,immutable-source", "/host:/data:cow,copy", "/host:/data:ro,lazy_copy"} {
		if _, err := parseHostMounts([]string{value}, nil); err == nil {
			t.Errorf("parseHostMounts accepted invalid managed CoW mount %q", value)
		}
	}
}

func TestParseCopiedHostMount(t *testing.T) {
	mounts, err := parseHostMounts(
		[]string{"/host/a:/data:copy"},
		[]string{"type=bind,source=/host/b,target=/config,copy=true"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 2 || !mounts[0].Copy || !mounts[1].Copy || mounts[0].ManagedCoW || mounts[1].ManagedCoW {
		t.Errorf("copied host mounts=%+v", mounts)
	}
}

func TestInspectManagedCoWHostMount(t *testing.T) {
	spec := &specs.Spec{
		Process: &specs.Process{},
		Mounts:  []specs.Mount{{Type: "bind", Source: "/host/lower", Destination: "/data", Options: []string{"rbind", "rw"}}},
		Annotations: map[string]string{
			ttcbundle.ImmutableHostMountsAnnotation:  `["/data"]`,
			ttcbundle.ManagedCoWHostMountsAnnotation: `["/data"]`,
		},
	}
	info := buildInspectInfo(ttcbundle.ContainerInfo{Name: "demo"}, spec, nil, "")
	if len(info.Mounts) != 1 || !info.Mounts[0].RW || info.Mounts[0].Mode != "rw,lazy_copy" {
		t.Errorf("managed CoW inspect mounts=%+v", info.Mounts)
	}
	if got, want := info.HostConfig.Binds, []string{"/host/lower:/data:rw,lazy_copy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("managed CoW binds=%q, want %q", got, want)
	}
	if got := info.TTC.ExternalViews; len(got) != 1 || !got[0].ManagedCoW || !got[0].ImmutableSourceAsserted || got[0].Readonly || got[0].Semantics != "branch-local-persistent-cow-over-user-asserted-immutable-host-lower" {
		t.Errorf("managed CoW external view=%+v", got)
	}
}

func TestInspectDirectHostMount(t *testing.T) {
	spec := &specs.Spec{
		Process: &specs.Process{},
		Mounts:  []specs.Mount{{Type: "bind", Source: "/host/data", Destination: "/data", Options: []string{"rbind", "rw"}}},
		Annotations: map[string]string{
			ttcbundle.DirectHostMountsAnnotation: `["/data"]`,
		},
	}
	info := buildInspectInfo(ttcbundle.ContainerInfo{Name: "demo"}, spec, nil, "")
	if len(info.Mounts) != 1 || !info.Mounts[0].RW || info.Mounts[0].Mode != "rw" {
		t.Errorf("direct inspect mounts=%+v", info.Mounts)
	}
	if got, want := info.HostConfig.Binds, []string{"/host/data:/data:rw"}; !reflect.DeepEqual(got, want) {
		t.Errorf("direct binds=%q, want %q", got, want)
	}
	if got := info.TTC.ExternalViews; len(got) != 1 || got[0].ManagedCoW || got[0].Readonly || got[0].Semantics != "shared-external-writable-view" {
		t.Errorf("direct external view=%+v", got)
	}
}

func TestInspectCopiedHostMount(t *testing.T) {
	spec := &specs.Spec{
		Process: &specs.Process{},
		Mounts: []specs.Mount{{
			Type: "ttcvol", Source: "/run/ttc/host-mounts/id", Destination: "/data", Options: []string{"rw"},
		}},
		Annotations: map[string]string{
			ttcbundle.CopiedHostMountsAnnotation: `{"/data":"/host/source"}`,
		},
	}
	info := buildInspectInfo(ttcbundle.ContainerInfo{Name: "demo"}, spec, nil, "")
	if len(info.Mounts) != 1 || info.Mounts[0].Type != "bind" || info.Mounts[0].Source != "/host/source" || info.Mounts[0].Mode != "rw,copy" {
		t.Errorf("copied inspect mounts=%+v", info.Mounts)
	}
	if got, want := info.HostConfig.Binds, []string{"/host/source:/data:rw,copy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied binds=%q, want %q", got, want)
	}
	if len(info.TTC.ExternalViews) != 0 {
		t.Errorf("copied mount reported as external view: %+v", info.TTC.ExternalViews)
	}
}

func TestColdBranchManifestRequiresGraphFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	legacy := coldBranchManifest{Version: 1, Container: "family", Branch: "main", PublicationID: "publication-1", Kind: "stop"}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readColdBranchManifest(path); err == nil || !strings.Contains(err.Error(), "snapshot-graph format 5") {
		t.Fatalf("legacy cold manifest error=%v", err)
	}
	root := ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	current := coldBranchManifest{
		Version: 5, Container: "family", Branch: "main", PublicationID: "publication-1", Kind: "stop",
		InternalMounts: []cluster.InternalMountDescriptor{{Destination: "/etc/hostname", Contents: []byte("worker\n"), Mode: 0644}},
		Filesystems: []coldFilesystemSnapshot{{Root: cluster.FilesystemRootDescriptor{
			Source: "rootfs-upper", RepositoryID: "0123456789abcdef0123456789abcdef",
			RestoreID: "0123456789abcdef0123456789abcdef",
			BranchID:  "main", Root: root.String(), NextInode: 2,
		}, Origins: []uint64{17}}},
	}
	data, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readColdBranchManifest(path); err != nil || len(got.Filesystems) != 1 || len(got.InternalMounts) != 1 || string(got.InternalMounts[0].Contents) != "worker\n" {
		t.Fatalf("current cold manifest=%+v, %v", got, err)
	}
	current.InternalMounts = append(current.InternalMounts, current.InternalMounts[0])
	data, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readColdBranchManifest(path); err == nil || !strings.Contains(err.Error(), "repeats internal mount") {
		t.Fatalf("duplicate internal mount error=%v", err)
	}
}

// Older builds published the device mounts of a family with GPUs, the
// drivers' files, beside the files that TTC writes: no reader accepted the
// manifest (an internal mount may have 1 MiB), and its publication never
// completed. Readers leave them out, and the publication, retried, writes
// the manifest back without them.
func TestColdBranchManifestLeavesOutTheNodesFiles(t *testing.T) {
	sharedRoot := t.TempDir()
	path := coldManifestPath(sharedRoot, "family", "main", "publication-1")
	manifest := coldBranchManifest{
		Version: 5, Container: "family", Branch: "main", PublicationID: "publication-1", Kind: "stop",
		InternalMounts: []cluster.InternalMountDescriptor{
			{Destination: "/etc/hostname", Contents: []byte("worker\n"), Mode: 0444},
			{Destination: "/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.615.71.10", Contents: make([]byte, 2<<20), Mode: 0755},
			{Destination: "/etc/hosts", Contents: []byte("127.0.0.1 localhost\n"), Mode: 0444},
			{Destination: "/usr/share/vulkan/icd.d/nvidia_icd.json", Contents: []byte("{}\n"), Mode: 0644},
		},
	}
	write := func() {
		t.Helper()
		if err := writeDurableJSON(path, &manifest); err != nil {
			t.Fatal(err)
		}
	}
	write()
	got, leftOut, err := readColdBranchManifestFile(path)
	if err != nil || !leftOut {
		t.Fatalf("reading an older build's manifest: left out %t, %v", leftOut, err)
	}
	if len(got.InternalMounts) != 2 || got.InternalMounts[0].Destination != "/etc/hostname" || got.InternalMounts[1].Destination != "/etc/hosts" {
		t.Fatalf("internal mounts read: %+v", got.InternalMounts)
	}

	containerDir := filepath.Join(sharedRoot, "containers", "family")
	info := ttcbundle.ContainerInfo{
		ID: "family", Name: "family", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "exited", PublicationID: "publication-1", StorageState: "publishing"}},
	}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	publisher := &branchPublisher{sharedRoot: sharedRoot, localRoot: t.TempDir()}
	result, err := publisher.Publish(context.Background(), ttcstorage.Intent{Container: "family", Branch: "main", PublicationID: "publication-1", Kind: "stop"})
	if err != nil || result.Manifest != path {
		t.Fatalf("publishing again = %+v, %v", result, err)
	}
	got, leftOut, err = readColdBranchManifestFile(path)
	if err != nil || leftOut || len(got.InternalMounts) != 2 {
		t.Fatalf("the manifest published again: left out %t, internal mounts %+v, %v", leftOut, got.InternalMounts, err)
	}
	if stat, err := os.Stat(path); err != nil || stat.Size() > 64<<10 {
		t.Fatalf("the manifest published again: %v, %v", stat, err)
	}

	// A file that TTC writes is still bounded.
	manifest.InternalMounts = []cluster.InternalMountDescriptor{{Destination: "/etc/hosts", Contents: make([]byte, 2<<20), Mode: 0444}}
	write()
	if _, err := readColdBranchManifest(path); err == nil || !strings.Contains(err.Error(), "invalid internal mount") {
		t.Fatalf("reading an oversized /etc/hosts: %v", err)
	}
}

// A removal of a branch on another node than the one that captured it
// cancels nothing in that node's queue. The record of the branch's
// container stays when the container is a physical runtime that hosts other
// branches of the family, and the intent failed for good, "branch "c4n5"
// does not exist": the node's retirement waited for it. A publication of a
// branch that its container's record no longer holds, nor the authority, is
// superseded, as one whose container's record is gone.
func TestPublicationOfABranchRemovedFromItsRuntimeIsSuperseded(t *testing.T) {
	sharedRoot := t.TempDir()
	containerDir := filepath.Join(sharedRoot, "containers", "runtime")
	info := ttcbundle.ContainerInfo{
		ID: "runtime", Name: "runtime", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{{ID: "kept", State: "exited", PublicationID: "publication-kept", StorageState: "publishing"}},
	}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	publisher := &branchPublisher{sharedRoot: sharedRoot, localRoot: t.TempDir()}
	for _, container := range []string{"runtime", "removed"} {
		intent := ttcstorage.Intent{
			Container: container, Branch: "c4n5", AuthorityContainer: "family", AuthorityBranch: "c4n5",
			PublicationID: "publication-1", Kind: "dehydrate", CaptureReady: true,
		}
		if _, err := publisher.Publish(context.Background(), intent); !errors.Is(err, ttcstorage.ErrPublicationSuperseded) {
			t.Fatalf("publishing a branch removed from %s: %v, want it superseded", container, err)
		}
		if _, err := publisher.CaptureAvailable(intent); !errors.Is(err, ttcstorage.ErrPublicationSuperseded) {
			t.Fatalf("waiting for the capture of a branch removed from %s: %v, want it superseded", container, err)
		}
	}
	// The record still holds the branch: its publication is its own.
	intent := ttcstorage.Intent{Container: "runtime", Branch: "kept", PublicationID: "publication-other", Kind: "dehydrate", CaptureReady: true}
	if _, err := publisher.Publish(context.Background(), intent); !errors.Is(err, ttcstorage.ErrPublicationSuperseded) || !strings.Contains(err.Error(), "branch now names") {
		t.Fatalf("publishing a branch that names another publication: %v", err)
	}
}

// A fork that failed after it forked a repository, as one that a GPU refuses
// does, left its source in the fresh origin the fork gave it. The failed fork
// abandoned that origin with the rest, and every later publication of the
// branch failed: "file does not exist". It keeps the origins branches work in.
func TestFailedForkKeepsTheOriginsItsSourceWorksIn(t *testing.T) {
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repository, err := manager.CreateWithOrigin("rootfs", 1001)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	fork, err := repository.BeginForkWithOrigins(ttcvolume.MainBranch, "child", 1002, 1003)
	if err != nil {
		t.Fatal(err)
	}
	if err := fork.Abort(); err != nil {
		t.Fatal(err)
	}
	// A repository is named once for each of its mounts; one removed since
	// holds nothing.
	inUse := filesystemOriginsInUse([]string{repository.Path(), repository.Path(), filepath.Join(t.TempDir(), "removed")})
	abandon, err := abandonedFilesystemOrigins([]ttcsnapshot.SnapshotID{1002, 1003}, inUse)
	if err != nil || !reflect.DeepEqual(abandon, []ttcsnapshot.SnapshotID{1003}) {
		t.Fatalf("a fork that failed after the repository's: abandons %v, %v; want the child's origin 1003", abandon, err)
	}
	// One that failed before abandons everything it allocated.
	abandon, err = abandonedFilesystemOrigins([]ttcsnapshot.SnapshotID{1004, 1005}, inUse)
	if err != nil || !reflect.DeepEqual(abandon, []ttcsnapshot.SnapshotID{1004, 1005}) {
		t.Fatalf("a fork that failed before the repository's: abandons %v, %v", abandon, err)
	}
	// Unread, the repositories might hold any of them: none is abandoned.
	unreadable := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unreadable, "branches"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unreadable, "branches", "main.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	abandon, err = abandonedFilesystemOrigins([]ttcsnapshot.SnapshotID{1002, 1003}, filesystemOriginsInUse([]string{repository.Path(), unreadable}))
	if err == nil || len(abandon) != 0 {
		t.Fatalf("unreadable repository: abandons %v, %v", abandon, err)
	}
}

func TestColdManifestIdentityRetainsActivatedFilesystemAncestor(t *testing.T) {
	manifest := coldBranchManifest{
		Container: "physical", Branch: "child", PublicationID: "publication-cold",
	}
	info := ttcbundle.ContainerInfo{ID: "physical"}
	for _, state := range []string{"running", "paused", "exited"} {
		branch := ttcbundle.BranchInfo{
			ID: "child", State: state, StorageState: "local",
			StorageManifest: "/shared/cold.json",
		}
		if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
			t.Errorf("activated %s ancestor rejected: %v", state, err)
		}
	}
	if err := validateColdManifestIdentity(info, ttcbundle.BranchInfo{
		ID: "child", State: "exited", StorageState: "shared", StorageManifest: "/shared/cold.json",
	}, manifest); err != nil {
		t.Fatalf("consumed stopped filesystem ancestor rejected: %v", err)
	}
	// A publication that failed after its commit left the branch in error
	// before a stop retired it: the manifest is still its ancestor.
	if err := validateColdManifestIdentity(info, ttcbundle.BranchInfo{
		ID: "child", State: "exited", StorageState: "error", StorageManifest: "/shared/cold.json",
	}, manifest); err != nil {
		t.Fatalf("stopped filesystem ancestor of a failed completion rejected: %v", err)
	}
	branch := ttcbundle.BranchInfo{
		ID: "child", State: "dehydrated", StorageState: "shared",
		PublicationID: "publication-cold",
	}
	if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
		t.Fatalf("matching cold publication rejected: %v", err)
	}
	branch.PublicationID = "publication-other"
	if err := validateColdManifestIdentity(info, branch, manifest); err == nil {
		t.Fatal("mismatched live publication was accepted")
	}
	branch.PublicationID = ""
	if err := validateColdManifestIdentity(info, branch, manifest); err == nil {
		t.Fatal("dehydrated branch without its publication fence was accepted")
	}
	branch.State, branch.StorageState = "running", "local"
	manifest.Container = "other"
	if err := validateColdManifestIdentity(info, branch, manifest); err == nil {
		t.Fatal("foreign physical manifest was accepted as an ancestor")
	}
}

// A branch renamed after its stop or dehydration began is still the
// manifest's, which names it by the old name: its start, cp of it and a
// fork of it were refused, "cold manifest belongs to ...@x, branch is
// ...@y". A fork's record names its source's manifest too, as a local
// branch of another name, which the manifest is not of.
func TestColdManifestIdentityFollowsARenamedBranch(t *testing.T) {
	manifest := coldBranchManifest{Container: "physical", Branch: "x", PublicationID: "publication-cold"}
	info := ttcbundle.ContainerInfo{ID: "physical"}
	for _, tc := range []struct {
		name   string
		branch ttcbundle.BranchInfo
		ok     bool
	}{
		{name: "dehydrated", branch: ttcbundle.BranchInfo{ID: "y", State: "dehydrated", StorageState: "shared", PublicationID: "publication-cold", Unplaced: true}, ok: true},
		{name: "publishing", branch: ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "publishing", PublicationID: "publication-cold"}, ok: true},
		{name: "stopped", branch: ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "shared", Unplaced: true}, ok: true},
		{name: "another publication", branch: ttcbundle.BranchInfo{ID: "y", State: "dehydrated", StorageState: "shared", PublicationID: "publication-other", Unplaced: true}},
		{name: "fork", branch: ttcbundle.BranchInfo{ID: "y", State: "running", StorageState: "local"}},
		{name: "fork exited", branch: ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "local"}},
		{name: "stopped, placed", branch: ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "shared"}},
		{name: "unplaced, failed", branch: ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "error", Unplaced: true}},
		{name: "unplaced, dehydrated", branch: ttcbundle.BranchInfo{ID: "y", State: "dehydrated", StorageState: "shared", Unplaced: true}},
	} {
		tc.branch.StorageManifest = "/shared/cold.json"
		err := validateColdManifestIdentity(info, tc.branch, manifest)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	other := manifest
	other.Container = "other"
	if err := validateColdManifestIdentity(info, ttcbundle.BranchInfo{
		ID: "y", State: "exited", StorageState: "shared", StorageManifest: "/shared/cold.json", Unplaced: true,
	}, other); err == nil {
		t.Fatal("another container's manifest was accepted")
	}
}

// A branch forked in a remote fork's target container names the container's
// transaction, which the authority retires once the fork is terminal and its
// target holds no placement. Completing the branch's dehydration made the
// fork independent, and failed on the retired transaction, "file does not
// exist", on every retry.
func TestAdvanceDehydratedForkPassesOverARetiredFork(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transactions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := advanceDehydratedFork(transactions, "fork-0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("completing the dehydration of a branch whose fork is retired: %v", err)
	}
}

// The runtime has no branch that is not live, and of one exited or
// dehydrated it answered that the branch "does not exist", or could not load
// the family's runtime at all. A pause, a resume and a fork are refused by the
// state the branch's record gives, as an exec is.
func TestLifecycleStateRefusal(t *testing.T) {
	info := ttcbundle.ContainerInfo{ID: "physical", Branches: []ttcbundle.BranchInfo{
		{ID: "live", State: "running"}, {ID: "held", State: "paused"},
		{ID: "gone", State: "exited"}, {ID: "cold", State: "dehydrated"},
	}}
	named := selector{container: "web", branch: "b"}
	for _, test := range []struct {
		branch, verb string
		states       []string
		refused      bool
	}{
		{"live", "pause", []string{"running", "paused"}, false},
		{"held", "resume", []string{"running", "paused"}, false},
		{"gone", "pause", []string{"running", "paused"}, true},
		{"cold", "resume", []string{"running", "paused"}, true},
		{"cold", "fork", []string{"running", "paused", "dehydrated", "dehydrating"}, false},
		{"gone", "fork", []string{"running", "paused", "dehydrated", "dehydrating"}, true},
	} {
		err := lifecycleStateRefusal(info, selector{container: "physical", branch: test.branch}, named, test.verb, test.states...)
		if refused := err != nil; refused != test.refused {
			t.Errorf("%s of a branch %s: %v, want refused %t", test.verb, test.branch, err, test.refused)
		} else if refused && !strings.Contains(err.Error(), "cannot "+test.verb+" web@b: branch is ") {
			t.Errorf("%s of a branch %s refused as %q", test.verb, test.branch, err)
		}
	}
}

// noise reads pseudo-random bytes, which do not compress, without end.
type noise struct{ x uint64 }

// Read implements io.Reader.
func (n *noise) Read(p []byte) (int, error) {
	for i := range p {
		n.x ^= n.x << 13
		n.x ^= n.x >> 7
		n.x ^= n.x << 17
		p[i] = byte(n.x)
	}
	return len(p), nil
}

// refusingFile takes room bytes, and refuses the rest for want of room.
type refusingFile struct{ room int }

// Write implements io.Writer.
func (f *refusingFile) Write(p []byte) (int, error) {
	if len(p) <= f.room {
		f.room -= len(p)
		return len(p), nil
	}
	n := f.room
	f.room = 0
	return n, &os.PathError{Op: "write", Path: "client-archive", Err: syscall.ENOSPC}
}

// A checkpoint whose memory the disk refused room said so twice, "exporting
// the branch's memory: write client-archive: no space left on device" and
// the refusal again on a line of its own, as closing the compressor returned
// its failed write's error again. It says so once.
func TestCompressingMemoryOntoAFullDiskSaysSoOnce(t *testing.T) {
	// The memory has no end: only the refusal ends its copy.
	_, err := compressMemory(&refusingFile{room: 1 << 20}, &noise{x: 1})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("compressing onto a full disk: got %v, want %v", err, syscall.ENOSPC)
	}
	if n := strings.Count(err.Error(), syscall.ENOSPC.Error()); n != 1 {
		t.Errorf("compressing onto a full disk said %q, which names the refusal %d times, want once", err, n)
	}
}

// A checkpoint of a branch that was not live named it by its family's
// physical ID, or a remote fork's by its hidden runtime, "branch
// 377aca74...@x does not exist or is not live", of one exited, missing or
// with no runtime alike. It names the branch as its user did and says what
// the branch is, as a pause does.
func TestCheckpointRefusalNamesTheBranchAsRequested(t *testing.T) {
	dataRoot := t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	const physical = "377aca746c7c7ecadb7407b5e58f8346eef2fc4e227eca41b2b609b83b1c2a7e"
	containerDir := filepath.Join(dataRoot, "containers", physical)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: physical, Name: "demo", BundleDir: bundleDir, State: "running",
		Branches: []ttcbundle.BranchInfo{
			{ID: defaultBranchID, State: "running", StorageState: "local"},
			{ID: "x", ParentID: defaultBranchID, State: "exited", StorageState: "local"},
			{ID: "d", ParentID: defaultBranchID, State: "dehydrated", StorageState: "local"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: filepath.Join(dataRoot, "runsc-root"), runsc: runsc, dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	for branch, want := range map[string]string{
		"x":             "cannot checkpoint demo@x: branch is exited",
		"d":             "cannot checkpoint demo@d: branch is dehydrated",
		"nosuch":        `branch "nosuch" does not exist`,
		defaultBranchID: "cannot checkpoint demo@main: branch is not live",
	} {
		destination := filepath.Join(t.TempDir(), "checkpoint.tar")
		err := b.checkpoint(checkpointRequest{target: selector{container: "demo", branch: branch}, destination: destination, compression: "none"}, io.Discard)
		if err == nil || err.Error() != want {
			t.Errorf("checkpoint of demo@%s: %v, want %q", branch, err, want)
		}
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			t.Errorf("checkpoint of demo@%s left %s: %v", branch, destination, err)
		}
	}
}

// A cp out of a cluster branch right after its stop failed, "cold manifest
// publication is ..., branch publication is ...": the branch had been
// rehydrated, which leaves its record naming its dehydration's manifest, an
// ancestor, and the stop's publication, still under way, named itself. Until
// a publication unplaces the branch, the node that ran it holds its current
// filesystem, which an offline command reads as it is; any other node, and
// that one once the branch is unplaced, materializes the branch's manifest.
func TestOfflineFilesystemIsTheHoldingNodesUntilUnplaced(t *testing.T) {
	const here = "node-a"
	const ancestor = "/shared/cold/manifests/ancestor.json"
	for _, test := range []struct {
		name       string
		branch     ttcbundle.BranchInfo
		held, cold bool
	}{
		{"running here", ttcbundle.BranchInfo{NodeID: here, StorageState: "local", StorageManifest: ancestor}, true, false},
		{"publishing here", ttcbundle.BranchInfo{NodeID: here, StorageState: "publishing", PublicationID: "publication-new", StorageManifest: ancestor}, true, false},
		{"published", ttcbundle.BranchInfo{StorageState: "shared", Unplaced: true, PublicationID: "publication-new", StorageManifest: "/shared/cold/manifests/new.json"}, false, true},
		{"publishing on another node", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "publishing", PublicationID: "publication-new", StorageManifest: ancestor}, false, true},
		{"materializing here", ttcbundle.BranchInfo{NodeID: here, StorageState: "materializing", StorageManifest: ancestor}, false, true},
		{"unplaced", ttcbundle.BranchInfo{NodeID: here, StorageState: "local", Unplaced: true, StorageManifest: ancestor}, false, true},
		{"never published, on another node", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "local"}, false, false},
	} {
		test.branch.ID, test.branch.State = "x", "exited"
		if held := offlineFilesystemHeldHere(here, test.branch); held != test.held {
			t.Errorf("%s: held here %t, want %t", test.name, held, test.held)
		}
		// A held filesystem is read as it is, as is one never published;
		// any other is materialized from its manifest, which there is none
		// of here.
		info := ttcbundle.ContainerInfo{ID: "family", Name: "family", Branches: []ttcbundle.BranchInfo{test.branch}}
		b := &runtimeBackend{nodeID: here, dataRoot: t.TempDir()}
		if _, _, err := b.readyOfflineFilesystem(info, test.branch); (err != nil) != test.cold {
			t.Errorf("%s: readying the filesystem: %v, want it materialized %t", test.name, err, test.cold)
		}
		standalone := &runtimeBackend{dataRoot: t.TempDir()}
		if _, _, err := standalone.readyOfflineFilesystem(info, test.branch); err != nil {
			t.Errorf("%s: a standalone daemon readied the filesystem: %v", test.name, err)
		}
	}
}

// A restart of a branch of a cluster put back the files of the manifest its
// record named: that of the publication the branch had been started or
// rehydrated from, or its source's, which a fork's record names. A branch
// published or dehydrated on a node, and started or rehydrated there again,
// lost all it had written since, and a fork of a branch started or
// rehydrated from a publication could not be restarted. A fresh start keeps
// the filesystem its node holds, as an offline command reads it, until a
// publication unplaces the branch.
func TestFreshStartKeepsTheFilesystemHeldHere(t *testing.T) {
	const here = "node-a"
	const ancestor = "/shared/cold/manifests/ancestor.json"
	for _, test := range []struct {
		name   string
		node   string
		branch ttcbundle.BranchInfo
		keep   bool
	}{
		{"restarted here", here, ttcbundle.BranchInfo{ID: "x", State: "exited", NodeID: here, StorageState: "local", StorageManifest: ancestor}, true},
		{"a fork restarted here", here, ttcbundle.BranchInfo{ID: "f", ParentID: "x", State: "exited", NodeID: here, StorageState: "local", StorageManifest: ancestor}, true},
		{"failed here", here, ttcbundle.BranchInfo{ID: "x", State: "failed", NodeID: here, StorageState: "local", StorageManifest: ancestor}, true},
		{"published", here, ttcbundle.BranchInfo{ID: "x", State: "exited", StorageState: "shared", Unplaced: true, PublicationID: "publication-new", StorageManifest: "/shared/cold/manifests/new.json"}, false},
		{"claimed here", here, ttcbundle.BranchInfo{ID: "x", State: "exited", NodeID: here, StorageState: "materializing", StorageManifest: ancestor}, false},
		{"run on another node", here, ttcbundle.BranchInfo{ID: "x", State: "exited", NodeID: "node-b", StorageState: "local", StorageManifest: ancestor}, false},
		{"standalone", "", ttcbundle.BranchInfo{ID: "x", State: "exited", StorageState: "local"}, false},
	} {
		if keep := freshStartKeepsFilesystem(test.node, test.branch); keep != test.keep {
			t.Errorf("%s: the start keeps the filesystem %t, want %t", test.name, keep, test.keep)
		}
	}
}

// A logs of a cluster branch right after its stop, on a node that did not
// hold it, failed "opening console log: file does not exist", and a cp
// "cold manifest publication is ..., branch publication is ...": the branch
// had been rehydrated, which leaves its record naming its dehydration's
// manifest, and its resolution took that record, which the stop's
// publication, committed, had yet to complete, for the publication's. Only
// the node that holds the branch reads such a record as it is.
func TestColdRecordOfAPublicationIsItsCompletionsOffTheHoldingNode(t *testing.T) {
	const here = "node-a"
	const ancestor = "/shared/cold/manifests/ancestor.json"
	const published = "/shared/cold/manifests/new.json"
	for _, test := range []struct {
		name        string
		branch      ttcbundle.BranchInfo
		publication string
		want        bool
	}{
		{"of no publication", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "publishing", PublicationID: "new", StorageManifest: ancestor}, "", true},
		{"of another publication", ttcbundle.BranchInfo{StorageState: "shared", Unplaced: true, PublicationID: "old", StorageManifest: ancestor}, "new", false},
		{"publishing here", ttcbundle.BranchInfo{NodeID: here, StorageState: "publishing", PublicationID: "new", StorageManifest: ancestor}, "new", true},
		{"first publishing here", ttcbundle.BranchInfo{NodeID: here, StorageState: "publishing", PublicationID: "new"}, "new", true},
		{"publishing on another node", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "publishing", PublicationID: "new", StorageManifest: ancestor}, "new", false},
		{"first publishing on another node", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "publishing", PublicationID: "new"}, "new", false},
		{"failing to complete", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "error", PublicationID: "new", StorageManifest: ancestor}, "new", false},
		{"failing to complete here", ttcbundle.BranchInfo{NodeID: here, StorageState: "error", PublicationID: "new", StorageManifest: ancestor}, "new", false},
		{"published", ttcbundle.BranchInfo{StorageState: "shared", Unplaced: true, PublicationID: "new", StorageManifest: published}, "new", true},
		{"materializing", ttcbundle.BranchInfo{NodeID: "node-b", StorageState: "materializing", PublicationID: "new", StorageManifest: published}, "new", true},
	} {
		test.branch.ID, test.branch.State = "x", "exited"
		if got := coldRecordOfPublication(here, test.branch, test.publication); got != test.want {
			t.Errorf("%s: the publication's record %t, want %t", test.name, got, test.want)
		}
	}
}

// The record of a family keeps its entry of a branch that moved, which the
// branch's own record outlives. Resolved by the branch's publication, the
// entry, which another node was still publishing from and which named an
// older manifest, stood for the publication that the branch's own record
// had completed. The node that holds the branch reads its entry as it is.
func TestResolutionOfAPublicationPassesOverARecordStillPublishingIt(t *testing.T) {
	root := t.TempDir()
	for _, info := range []ttcbundle.ContainerInfo{{
		ID: "family", Name: "web", State: "exited",
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "exited", NodeID: "node-b", StorageState: "publishing", PublicationID: "publication-current", StorageManifest: "/shared/ancestor-manifest"}},
	}, {
		ID: "physical", Name: "physical", State: "exited", DistributedFamilyID: "family",
		Branches: []ttcbundle.BranchInfo{{ID: "transaction", State: "exited", StorageState: "shared", Unplaced: true, PublicationID: "publication-current", StorageManifest: "/shared/current-manifest"}},
	}} {
		containerDir := filepath.Join(root, "containers", info.ID)
		info.BundleDir = filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	logical, err := ttcbundle.Store{Root: root}.LoadRuntimeContainer("family")
	if err != nil {
		t.Fatal(err)
	}
	for node, want := range map[string]string{"node-a": "physical@transaction", "node-b": "family@main"} {
		backend := &runtimeBackend{dataRoot: root, nodeID: node}
		physical, branch, err := backend.resolveDistributedPersistentBranch(logical, "main", "publication-current")
		if err != nil {
			t.Fatalf("%s: %v", node, err)
		}
		if got := physical.ID + "@" + branch; got != want {
			t.Errorf("%s resolved %s, want %s", node, got, want)
		}
	}
}

// A commit or a diff of a cluster branch that ran on another node, and that
// its stop had published, read the repository its runtime's spec names under
// this node's root, which holds nothing of it: "opening rootfs upper: open
// .../local-a/containers/fork-.../rootfs-upper: no such file or directory",
// from any node but the one it ran on. They read the branch from its
// manifest, as a cp does, which here is missing.
func TestCommitAndDiffReadAPublishedBranchFromItsManifest(t *testing.T) {
	dataRoot := t.TempDir()
	containerDir := filepath.Join(dataRoot, "containers", "demo")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dataRoot, "shared", "cold", "manifests", "x.json")
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "demo", Name: "demo", BundleDir: bundleDir, State: "running",
		Branches: []ttcbundle.BranchInfo{
			{ID: defaultBranchID, NodeID: "node-b", State: "running", StorageState: "local"},
			{ID: "x", ParentID: defaultBranchID, State: "exited", StorageState: "shared", Unplaced: true, PublicationID: "publication-x", StorageManifest: manifest},
		},
	}); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{nodeID: "node-a", dataRoot: dataRoot, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	const want = `durable branch "x"`
	if _, err := b.commit(selector{container: "demo", branch: "x"}, "demo-x:latest", imageCommitOptions{}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("commit of a published branch: %v, want its manifest read", err)
	}
	if _, err := b.diff(selector{container: "demo", branch: "x"}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("diff of a published branch: %v, want its manifest read", err)
	}
}

// A publication's capture of a branch took the branch's tree for its diff
// base, as a fork's child takes the fork point: a fork or a main branch
// stopped on one node and started or rehydrated on another showed none of
// the changes it had made before. The capture keeps the branch's base, or
// none.
func TestPublicationCaptureKeepsTheBranchsDiffBase(t *testing.T) {
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repository, err := manager.CreateWithOrigin("rootfs", 1001)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	if _, err := repository.CreateRegular(ttcvolume.MainBranch, ttcvolume.RootInode, "motd", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := repository.ForkWithOrigins(ttcvolume.MainBranch, "x", 1002, 1003); err != nil {
		t.Fatal(err)
	}
	if err := repository.Unlink("x", ttcvolume.RootInode, "motd"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateRegular("x", ttcvolume.RootInode, "f", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	origin := uint64(1004)
	for _, source := range []string{"x", ttcvolume.MainBranch} {
		want, err := repository.BranchDiff(source)
		if err != nil || len(want) == 0 {
			t.Fatalf("diff of %s: %v, %v; want changes", source, want, err)
		}
		capture := "ttc-publish-" + source
		fork, err := beginPublicationCapture(repository, source, capture, []uint64{origin, origin + 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := fork.Commit(); err != nil {
			t.Fatal(err)
		}
		origin += 2
		if got, err := repository.BranchDiff(capture); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("diff of the capture of %s: %v, %v; want %v", source, got, err, want)
		}
	}
}

// A canceled publication's cleanup canceled every handoff it began. One that
// had reached the shared coordinator, which then held its baseline and its
// mutations as numbered, began again from one, which the coordinator refused
// for good, "handoff retry does not match mutation 1": the origin stayed
// frozen, and every fork sharing it waited. A handoff whose bridge the
// publication recorded, as it does before it contacts the coordinator, is
// adopted as the origin's own and rolled forward; one another operation
// recorded is that one's; one with no bridge is canceled.
func TestCanceledPublicationKeepsAHandoffItMaySend(t *testing.T) {
	root := t.TempDir()
	const ours, theirs = "publication-ours", "publication-theirs"
	for origin, intent := range map[ttcsnapshot.SnapshotID]sharedPublicationBridgeIntent{
		2: {Kind: sharedPublicationBridgePublication, Family: "family", Branch: "main", PublicationID: ours},
		3: {Kind: sharedPublicationBridgePublication, Family: "family", Branch: "other", PublicationID: theirs},
		4: {Kind: sharedPublicationBridgeOrigin},
	} {
		intent.Version, intent.Snapshot, intent.CreatedAt = sharedPublicationBridgeIntentVersion, uint64(origin), time.Now().UTC()
		if err := persistSharedPublicationBridgeIntent(root, intent); err != nil {
			t.Fatal(err)
		}
	}
	for origin, want := range map[ttcsnapshot.SnapshotID][2]bool{1: {true, false}, 2: {false, true}, 3: {false, false}, 4: {false, false}} {
		cancel, adopt, err := canceledOriginHandoffBridge(root, ours, origin)
		if err != nil || cancel != want[0] || adopt != want[1] {
			t.Errorf("origin %d: cancel %t, adopt %t, %v; want %t, %t", origin, cancel, adopt, err, want[0], want[1])
		}
	}
	// The canceled publication is no longer live in the authority.
	if err := adoptOriginHandoff(root, 2, &cluster.AuthorityState{}); err != nil {
		t.Fatal(err)
	}
	if bridge, found, err := loadSharedPublicationBridgeIntent(root, 2); err != nil || !found || bridge.Kind != sharedPublicationBridgeOrigin {
		t.Fatalf("adopted handoff's bridge: %+v, %t, %v; want the origin's own", bridge, found, err)
	}
}

// A fork's memory roots retain what the source's do, which a snapshot frozen
// for a handoff refuses: the fork waits the handoff out before it forks the
// runtime, rather than fork, fail and destroy its children.
func TestGraphMemoryRootsFrozen(t *testing.T) {
	graph, err := ttcsnapshot.Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{snapshotGraph: graph}
	object := ttcsnapshot.ObjectID{Snapshot: origin, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String()
	if err := b.graphMemoryRootsFrozen([]string{object}); err != nil {
		t.Fatalf("roots of a snapshot not frozen: %v", err)
	}
	if err := graph.Seal(origin, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	if err := graph.FreezeSnapshotLedgerHandoff(origin); err != nil {
		t.Fatal(err)
	}
	if err := b.graphMemoryRootsFrozen([]string{object}); !frozenForAuthorityHandoff(err) {
		t.Fatalf("roots of a frozen snapshot: %v, want a handoff's refusal", err)
	}
}

func TestColdExecConsolePackRoundTrip(t *testing.T) {
	shared, active := t.TempDir(), t.TempDir()
	info := ttcbundle.ContainerInfo{ID: "physical", ConsoleLogMaxFiles: 3}
	directory := coldExecConsoleDir(active, info.ID, "main")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(directory, "build.log")
	if err := os.WriteFile(ttcconsole.GenerationPath(logPath, 1), []byte("older\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("newer\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(shared, info.ID, "main", "publication-console")
	logs, size, err := captureColdExecConsolePack(active, info, "main", manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].ExecID != "build" || logs[0].Offset != 0 || logs[0].Length != uint64(len("older\nnewer\n")) || size != logs[0].Length {
		t.Fatalf("console descriptors=%+v size=%d", logs, size)
	}
	manifest := coldBranchManifest{
		Version: 5, Container: info.ID, Branch: "main", PublicationID: "publication-console", Kind: "stop",
		ExecConsoleLogs: logs, ConsolePackSize: size,
	}
	if err := writeDurableJSON(manifestPath, &manifest); err != nil {
		t.Fatal(err)
	}
	loaded, err := readColdBranchManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(directory); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	// A previous residence may leave a prefix in this node's disposable cache.
	if err := os.WriteFile(logPath, []byte("older\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installColdExecConsolePack(active, info, "main", loaded, manifestPath); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(logPath); err != nil || string(got) != "older\nnewer\n" {
		t.Fatalf("restored console output=%q, err=%v", got, err)
	}
	if err := installColdExecConsolePack(active, info, "main", loaded, manifestPath); err != nil {
		t.Fatalf("idempotent restore: %v", err)
	}
	if got, err := os.ReadFile(logPath); err != nil || string(got) != "older\nnewer\n" {
		t.Fatalf("idempotent restored console output=%q, err=%v", got, err)
	}
}

// consoleFrames is lines as a console log holds them, each a frame of the
// branch's standard output.
func consoleFrames(t *testing.T, lines ...string) []byte {
	t.Helper()
	var frames bytes.Buffer
	for _, line := range lines {
		if err := ttcconsole.WriteFrame(&frames, ttcconsole.StreamStdout, []byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	return frames.Bytes()
}

// writeBranchConsoleLog writes the generations of the console log of the
// branch of info in the store, and what retention dropped of it, if
// anything.
func writeBranchConsoleLog(t *testing.T, store ttcbundle.Store, info ttcbundle.ContainerInfo, branch string, generations map[int][]byte, retention *ttcconsole.RetentionStats) ttcbundle.ConsolePaths {
	t.Helper()
	paths := store.BranchConsolePathsOf(info.ID, branch)
	if err := os.MkdirAll(paths.FamilyDir, 0700); err != nil {
		t.Fatal(err)
	}
	for generation, data := range generations {
		if err := os.WriteFile(ttcconsole.GenerationPath(paths.Log, generation), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if retention != nil {
		if err := writeDurableJSON(paths.RetentionStats, retention); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

// The logs of a stopped or dehydrated cluster branch failed on every node
// but the one it had run on, "opening console log: file does not exist", and
// on that one too once it removed the family's files: the node kept the log
// in its own root, of which the branch's publication kept nothing. A branch
// rehydrated on another node went on with a log that had none of what it had
// printed before. The publication keeps the log, generation by generation,
// with what retention dropped of it, and the node that rehydrates the branch
// puts the log back as it was.
func TestColdConsoleLogRoundTrip(t *testing.T) {
	shared := t.TempDir()
	nodeA := ttcbundle.Store{Root: shared, ActiveRoot: t.TempDir()}
	nodeB := ttcbundle.Store{Root: shared, ActiveRoot: t.TempDir()}
	info := ttcbundle.ContainerInfo{ID: "physical", ConsoleLogMaxFiles: 3}
	older, newer := consoleFrames(t, "older\n"), consoleFrames(t, "newer\n", "newest\n")
	writeBranchConsoleLog(t, nodeA, info, "main", map[int][]byte{1: older, 0: newer}, &ttcconsole.RetentionStats{EvictedBytes: 42, EvictedGenerations: 1})
	publish := func(branch string) (string, coldBranchManifest) {
		t.Helper()
		path := coldManifestPath(shared, info.ID, branch, "publication-"+branch)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		log, err := captureColdConsoleLog(nodeA, info, branch, path)
		if err != nil {
			t.Fatalf("capturing the log of %s: %v", branch, err)
		}
		manifest := coldBranchManifest{Version: 5, Container: info.ID, Branch: branch, PublicationID: "publication-" + branch, Kind: "stop", ConsoleLog: log}
		if err := writeDurableJSON(path, &manifest); err != nil {
			t.Fatal(err)
		}
		loaded, err := readColdBranchManifest(path)
		if err != nil {
			t.Fatalf("reading the publication of %s: %v", branch, err)
		}
		return path, loaded
	}
	manifestPath, manifest := publish("main")
	want := []coldConsoleLogGeneration{{Generation: 1, Size: uint64(len(older))}, {Generation: 0, Size: uint64(len(newer))}}
	if log := manifest.ConsoleLog; log == nil || !reflect.DeepEqual(log.Generations, want) || log.Retention == nil || log.Retention.EvictedBytes != 42 || log.Retention.EvictedGenerations != 1 {
		t.Fatalf("published log %+v, want generations %+v and what retention dropped", log, want)
	}
	if got, err := os.ReadFile(coldConsoleLogPath(manifestPath)); err != nil || !bytes.Equal(got, append(append([]byte(nil), older...), newer...)) {
		t.Fatalf("published log holds %q, %v; want its generations oldest first", got, err)
	}
	// Node b holds a log of the branch from an earlier residence, which the
	// publication's replaces, generation by generation.
	paths := writeBranchConsoleLog(t, nodeB, info, "main", map[int][]byte{2: consoleFrames(t, "stale 2\n"), 1: consoleFrames(t, "stale 1\n"), 0: consoleFrames(t, "stale 0\n")}, &ttcconsole.RetentionStats{EvictedBytes: 7, EvictedGenerations: 3})
	for install := 1; install <= 2; install++ {
		if err := installColdConsoleLog(nodeB, info, "main", manifest, manifestPath); err != nil {
			t.Fatalf("install %d: %v", install, err)
		}
		for generation, want := range map[int][]byte{1: older, 0: newer} {
			if got, err := os.ReadFile(ttcconsole.GenerationPath(paths.Log, generation)); err != nil || !bytes.Equal(got, want) {
				t.Errorf("install %d: generation %d holds %q, %v; want %q", install, generation, got, err, want)
			}
		}
		if stats, err := ttcconsole.ReadRetentionStats(paths.RetentionStats); err != nil || stats.EvictedBytes != 42 || stats.EvictedGenerations != 1 {
			t.Errorf("install %d: retention %+v, %v; want the publication's", install, stats, err)
		}
		entries, err := os.ReadDir(paths.FamilyDir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		if want := []string{"main.log", "main.log.1", "main.log.retention.json"}; !reflect.DeepEqual(names, want) {
			t.Errorf("install %d: node b's console directory holds %q, want %q", install, names, want)
		}
	}
	// An empty log is published with no file, and a log never written as
	// none. Either replaces the node's log, and leaves no count of what
	// retention dropped of the log replaced.
	writeBranchConsoleLog(t, nodeA, info, "quiet", map[int][]byte{0: nil}, nil)
	for _, branch := range []string{"quiet", "silent"} {
		path, manifest := publish(branch)
		if _, err := os.Stat(coldConsoleLogPath(path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("publication of %s left a log file: %v", branch, err)
		}
		paths := writeBranchConsoleLog(t, nodeB, info, branch, map[int][]byte{1: consoleFrames(t, "stale 1\n"), 0: consoleFrames(t, "stale 0\n")}, &ttcconsole.RetentionStats{EvictedBytes: 7, EvictedGenerations: 3})
		if err := installColdConsoleLog(nodeB, info, branch, manifest, path); err != nil {
			t.Fatalf("installing the log of %s: %v", branch, err)
		}
		for generation := 0; generation < 3; generation++ {
			got, err := os.ReadFile(ttcconsole.GenerationPath(paths.Log, generation))
			if branch == "quiet" && generation == 0 {
				if err != nil || len(got) != 0 {
					t.Errorf("log of %s holds %q, %v; want it empty", branch, got, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("log of %s has generation %d: %q, %v", branch, generation, got, err)
			}
		}
		if _, err := os.Stat(paths.RetentionStats); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("log of %s keeps the replaced log's retention: %v", branch, err)
		}
	}
	// A publication of an older build kept no log, and leaves the node's.
	legacy := manifest
	legacy.ConsoleLog = nil
	if err := installColdConsoleLog(nodeB, info, "main", legacy, manifestPath); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(paths.Log); err != nil || !bytes.Equal(got, newer) {
		t.Errorf("a publication without a log replaced node b's: %q, %v", got, err)
	}
	// The manifest describes the published file, which must agree with it.
	for name, change := range map[string]func(*coldBranchManifest){
		"generations out of order": func(m *coldBranchManifest) {
			m.ConsoleLog.Generations[0], m.ConsoleLog.Generations[1] = m.ConsoleLog.Generations[1], m.ConsoleLog.Generations[0]
		},
		"a negative generation": func(m *coldBranchManifest) { m.ConsoleLog.Generations[1].Generation = -1 },
		"an overflowing size":   func(m *coldBranchManifest) { m.ConsoleLog.Generations[0].Size = math.MaxInt64 },
		"a size not the file's": func(m *coldBranchManifest) { m.ConsoleLog.Generations[0].Size++ },
	} {
		changed := manifest
		log := *manifest.ConsoleLog
		log.Generations = append([]coldConsoleLogGeneration(nil), log.Generations...)
		changed.ConsoleLog = &log
		change(&changed)
		if _, err := validateColdBranchManifest(manifestPath, changed); err == nil {
			t.Errorf("a published log with %s was accepted", name)
		}
	}
}

// A branch rehydrated on a node other than the one it was dehydrated on
// went on with a log that had none of what it had printed before. The node
// puts back the log that the branch's publication kept, before the branch's
// filesystems, which here the manifest is missing.
func TestRehydrationPutsBackThePublishedConsoleLog(t *testing.T) {
	dataRoot, localRoot := t.TempDir(), t.TempDir()
	info := ttcbundle.ContainerInfo{ID: "demo", Name: "demo", BundleDir: filepath.Join(dataRoot, "containers", "demo", "bundle")}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(dataRoot, info.ID, "x", "publication-x")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	printed := consoleFrames(t, "printed before\n")
	if err := os.WriteFile(coldConsoleLogPath(manifestPath), printed, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(manifestPath, &coldBranchManifest{
		Version: 5, Container: info.ID, Branch: "x", PublicationID: "publication-x", Kind: "stop",
		ConsoleLog: &coldConsoleLog{Generations: []coldConsoleLogGeneration{{Generation: 0, Size: uint64(len(printed))}}},
	}); err != nil {
		t.Fatal(err)
	}
	branch := ttcbundle.BranchInfo{ID: "x", State: "dehydrated", StorageState: "shared", Unplaced: true, PublicationID: "publication-x", StorageManifest: manifestPath}
	b := &runtimeBackend{nodeID: "node-b", dataRoot: dataRoot, localRoot: localRoot}
	if err := b.ensureLocalColdBranch(info, branch); err == nil || !strings.Contains(err.Error(), "omits filesystem graph roots") {
		t.Fatalf("materializing a branch without filesystems: %v", err)
	}
	log := b.containerStore().BranchConsolePathsOf(info.ID, "x").Log
	if got, err := os.ReadFile(log); err != nil || !bytes.Equal(got, printed) {
		t.Errorf("node b's log of the branch holds %q, %v; want %q", got, err, printed)
	}
}

// A publication keeps the branch's console log beside its manifest: the
// generations of it that the node the branch ran on kept, and the count of
// what retention dropped of it.
func TestPublicationKeepsTheBranchsConsoleLog(t *testing.T) {
	sharedRoot, localRoot := t.TempDir(), t.TempDir()
	containerDir := filepath.Join(sharedRoot, "containers", "family")
	info := ttcbundle.ContainerInfo{
		ID: "family", Name: "family", BundleDir: filepath.Join(containerDir, "bundle"), ConsoleLogMaxFiles: 2,
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "exited", PublicationID: "publication-1", StorageState: "publishing"}},
	}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	older, newer := consoleFrames(t, "older\n"), consoleFrames(t, "newer\n")
	writeBranchConsoleLog(t, ttcbundle.Store{Root: sharedRoot, ActiveRoot: localRoot}, info, "main", map[int][]byte{1: older, 0: newer}, &ttcconsole.RetentionStats{EvictedBytes: 9, EvictedGenerations: 1})
	publisher := &branchPublisher{sharedRoot: sharedRoot, localRoot: localRoot}
	result, err := publisher.Publish(context.Background(), ttcstorage.Intent{Container: "family", Branch: "main", PublicationID: "publication-1", Kind: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := readColdBranchManifest(result.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	want := []coldConsoleLogGeneration{{Generation: 1, Size: uint64(len(older))}, {Generation: 0, Size: uint64(len(newer))}}
	if log := manifest.ConsoleLog; log == nil || !reflect.DeepEqual(log.Generations, want) || log.Retention == nil || log.Retention.EvictedBytes != 9 {
		t.Fatalf("published console log %+v, want generations %+v and what retention dropped", log, want)
	}
	if got, err := os.ReadFile(coldConsoleLogPath(result.Manifest)); err != nil || !bytes.Equal(got, append(append([]byte(nil), older...), newer...)) {
		t.Fatalf("published console log holds %q, %v", got, err)
	}
}

// The logs of a stopped or dehydrated cluster branch failed on every node
// but the one it had run on, "opening console log: file does not exist", and
// on that one once it removed the family's files. An unplaced branch's logs
// are those its publication kept, on any node; a placed branch's, its
// node's, as are those of a branch whose publication, of an older build,
// kept none.
func TestLogsOfAnUnplacedBranchAreItsPublications(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\necho \"unexpected command: $*\" >&2\nexit 2\n"), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	dataRoot, localRoot := filepath.Join(dir, "shared"), filepath.Join(dir, "local")
	containerDir := filepath.Join(dataRoot, "containers", "demo")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{ID: "demo", Name: "demo", BundleDir: bundleDir, State: "exited", CreatedAt: time.Now()}
	local := ttcbundle.Store{Root: dataRoot, ActiveRoot: localRoot}
	// Each branch's publication, and the log this node holds of it.
	publish := func(branch string, log *coldConsoleLog, published []byte) string {
		t.Helper()
		path := coldManifestPath(dataRoot, info.ID, branch, "publication-"+branch)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if published != nil {
			if err := os.WriteFile(coldConsoleLogPath(path), published, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeDurableJSON(path, &coldBranchManifest{Version: 5, Container: info.ID, Branch: branch, PublicationID: "publication-" + branch, Kind: "stop", ConsoleLog: log}); err != nil {
			t.Fatal(err)
		}
		writeBranchConsoleLog(t, local, info, branch, map[int][]byte{0: consoleFrames(t, "this node's log of "+branch+"\n")}, nil)
		return path
	}
	one, two := consoleFrames(t, "one\n"), consoleFrames(t, "two\n", "three\n")
	whole := &coldConsoleLog{Generations: []coldConsoleLogGeneration{{Generation: 1, Size: uint64(len(one))}, {Generation: 0, Size: uint64(len(two))}}}
	published := append(append([]byte(nil), one...), two...)
	unplaced := func(branch, state, manifest string) ttcbundle.BranchInfo {
		return ttcbundle.BranchInfo{ID: branch, ParentID: defaultBranchID, State: state, StorageState: "shared", Unplaced: true, PublicationID: "publication-" + branch, StorageManifest: manifest}
	}
	info.Branches = []ttcbundle.BranchInfo{
		{ID: defaultBranchID, State: "dehydrated", NodeID: "node-b", StorageState: "local"},
		unplaced("stopped", "exited", publish("stopped", whole, published)),
		unplaced("cold", "dehydrated", publish("cold", whole, published)),
		unplaced("quiet", "exited", publish("quiet", &coldConsoleLog{Generations: []coldConsoleLogGeneration{{Generation: 0}}}, nil)),
		unplaced("older", "dehydrated", publish("older", nil, nil)),
		unplaced("cut", "exited", publish("cut", whole, published[:len(published)-1])),
		{ID: "placed", ParentID: defaultBranchID, State: "dehydrated", NodeID: "node-b", StorageState: "local", StorageManifest: publish("placed", whole, published)},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	b := &runtimeBackend{root: "/runtime", runsc: runsc, nodeID: "node-b", dataRoot: dataRoot, localRoot: localRoot, stdout: &stdout, stderr: &stderr}
	for _, test := range []struct {
		branch string
		tail   int
		want   string
	}{
		{"stopped", -1, "one\ntwo\nthree\n"},
		{"stopped", 2, "two\nthree\n"},
		{"cold", -1, "one\ntwo\nthree\n"},
		{"quiet", -1, ""},
		{"older", -1, "this node's log of older\n"},
		{"placed", -1, "this node's log of placed\n"},
	} {
		stdout.Reset()
		if err := b.logs(selector{container: "demo", branch: test.branch}, logsOptions{Tail: test.tail, Follow: true}); err != nil || stdout.String() != test.want {
			t.Errorf("logs of demo@%s, tail %d: %v, %q; want %q", test.branch, test.tail, err, stdout.String(), test.want)
		}
	}
	stdout.Reset()
	if err := b.logs(selector{container: "demo", branch: "cut"}, logsOptions{Tail: -1}); err == nil || !strings.Contains(err.Error(), "cold console log has size") {
		t.Errorf("logs of a branch whose published log is cut short: %v, %q; want the manifest refused", err, stdout.String())
	}
}

// A publication's console log goes with its manifest, as its exec console
// pack does, however recent, and one that a crash left without its manifest
// goes once it is older than the manifests' grace.
func TestColdStorageCollectsPublishedConsoleLogs(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	directory := filepath.Join(shared, "cold", "manifests", "family", "branch")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	unreferenced := filepath.Join(directory, "0000000000000001.json")
	collected := []string{unreferenced, coldConsolePackPath(unreferenced), coldConsoleLogPath(unreferenced), filepath.Join(directory, "0000000000000002.console.log"), filepath.Join(directory, "0000000000000003.console.pack")}
	kept := []string{filepath.Join(directory, "0000000000000004.console.log"), filepath.Join(directory, "operator-note.log")}
	for _, path := range append(append([]string(nil), collected...), kept...) {
		if err := os.WriteFile(path, []byte("published"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-time.Hour)
	for _, path := range []string{unreferenced, collected[3], collected[4], kept[1]} {
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if err := collectColdStorageOlderThan(shared, local, nil, nil, nil, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, path := range collected {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s remains: %v", filepath.Base(path), err)
		}
	}
	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was collected: %v", filepath.Base(path), err)
		}
	}
}

func TestColdDehydrationManifestRequiresSameOriginControlRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	manifest := coldBranchManifest{
		Version: 5, Container: "family", Branch: "main", PublicationID: "publication-1", Kind: "dehydrate",
		MemorySnapshot: 17,
		ControlRoot:    ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 9, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	}
	write := func() {
		data, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err := readColdBranchManifest(path); err != nil {
		t.Fatalf("graph-native dehydration manifest rejected: %v", err)
	}
	manifest.ControlRoot = ttcsnapshot.ObjectID{Snapshot: 18, Ordinal: 9, Kind: ttcsnapshot.ObjectKindMetadata}.String()
	write()
	if _, err := readColdBranchManifest(path); err == nil || !strings.Contains(err.Error(), "graph-native control state") {
		t.Fatalf("foreign control origin error=%v", err)
	}
}

func TestColdStorageReclaimsRetiredGraphHandoffManifest(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	root := filepath.Join(shared, "cluster", "memory-manifests")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	retired := filepath.Join(root, "fork-retired.manifest")
	live := filepath.Join(root, "fork-live.manifest")
	independent := filepath.Join(root, "fork-independent.manifest")
	unbound := filepath.Join(root, "fork-unbound.manifest")
	unknown := filepath.Join(root, "operator-note.manifest")
	for _, path := range []string{retired, live, independent, unbound, unknown} {
		if err := os.WriteFile(path, []byte("descriptor"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	catalog := transactionListCatalog{records: []cluster.Transaction{
		{Identity: cluster.ForkIdentity{TransactionID: "fork-live"}, State: cluster.TransactionPublished},
		{
			Identity:     cluster.ForkIdentity{TransactionID: "fork-independent"},
			State:        cluster.TransactionIndependent,
			GraphHandoff: &cluster.GraphHandoffDescriptor{GraphManifest: filepath.Join("cluster", "memory-manifests", "fork-independent.manifest")},
		},
		{Identity: cluster.ForkIdentity{TransactionID: "fork-unbound"}, State: cluster.TransactionIndependent},
	}}
	if err := collectColdStorage(shared, local, nil, catalog, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(retired); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired graph handoff manifest remains: %v", err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("unknown file was not left untouched: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("nonterminal graph handoff manifest was reclaimed: %v", err)
	}
	if _, err := os.Stat(independent); err != nil {
		t.Fatalf("bound independent graph handoff manifest was reclaimed: %v", err)
	}
	if _, err := os.Stat(unbound); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unbound terminal graph handoff manifest remains: %v", err)
	}
}

func TestFinalColdStorageCollectionHasNoPublicationGraceResidue(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	orphan := filepath.Join(shared, "cold", "manifests", "family", "branch", "0000000000000001.json")
	if err := os.MkdirAll(filepath.Dir(orphan), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("uncommitted"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := collectColdStorage(shared, local, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("ordinary grace did not retain a recent publication: %v", err)
	}
	if err := collectColdStorageOlderThan(shared, local, nil, nil, nil, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("final collection retained unreachable publication: %v", err)
	}
}

func TestColdStorageRetainsDistributedPhysicalBranchManifest(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	const physicalID = "fork-physical-child"
	manifestPath := coldManifestPath(shared, physicalID, "child", "publication-child")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	root := ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	manifest := coldBranchManifest{
		Version: 5, Container: physicalID, Branch: "child", PublicationID: "publication-child", Kind: "stop",
		Filesystems: []coldFilesystemSnapshot{{Root: cluster.FilesystemRootDescriptor{
			Source: "rootfs-upper", RepositoryID: "0123456789abcdef0123456789abcdef",
			RestoreID: "0123456789abcdef0123456789abcdef", BranchID: "child",
			Root: root.String(), NextInode: 2,
		}, Origins: []uint64{17}}},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(manifestPath, old, old); err != nil {
		t.Fatal(err)
	}
	containerDir := filepath.Join(shared, "containers", physicalID)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: physicalID, Name: physicalID, BundleDir: bundleDir,
		DistributedFamilyID: "logical-family", DistributedForkTransactionID: "fork-child",
		Branches: []ttcbundle.BranchInfo{{
			ID: "child", State: "dehydrated", StorageState: "shared", PublicationID: "publication-child", StorageManifest: manifestPath,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := collectColdStorageOlderThan(shared, local, nil, nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("distributed physical branch manifest was reclaimed: %v", err)
	}
}

func TestColdStorageRetainsAuthorityBranchBackingAfterPhysicalCleanup(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	manifestPath := coldManifestPath(shared, "fork-old-physical", "fork-old-physical", "publication-old")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	root := ttcsnapshot.ObjectID{Snapshot: 29, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	manifest := coldBranchManifest{
		Version: 5, Container: "fork-old-physical", Branch: "fork-old-physical", PublicationID: "publication-old", Kind: "stop",
		Filesystems: []coldFilesystemSnapshot{{Root: cluster.FilesystemRootDescriptor{
			Source: "rootfs-upper", RepositoryID: "0123456789abcdef0123456789abcdef",
			RestoreID: "0123456789abcdef0123456789abcdef", BranchID: "fork-old-physical",
			Root: root.String(), NextInode: 2,
		}, Origins: []uint64{29}}},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(manifestPath, old, old); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(shared, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	authority := &cluster.AuthorityState{Branches: map[string]cluster.BranchAuthority{
		"logical-family\x00main": {
			FamilyID: "logical-family", BranchID: "main", Lifecycle: "running",
			Roots: cluster.DurableRoots{FilesystemRoot: filepath.ToSlash(relative)},
		},
	}}
	// The old physical container record has already been removed. The logical
	// branch the authority records is nevertheless still allowed to fault from this immutable
	// manifest, so terminal collection must retain it.
	if err := collectColdStorageOlderThan(shared, local, nil, nil, authority, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("authority-selected branch backing was reclaimed: %v", err)
	}
}

func TestEmitCapacityRequestCoalescesUntilAcknowledged(t *testing.T) {
	dataRoot := t.TempDir()
	backend := &runtimeBackend{
		dataRoot: dataRoot,
		distributedSource: &distributedSourceRuntime{capabilities: cluster.Capabilities{
			Architecture: "amd64",
			RepositoryID: "shared-repository",
		}},
	}
	source := cluster.NodeRecord{
		NodeID:             "node-a",
		MemoryTargetBytes:  8 << 30,
		MemoryCurrentBytes: 9 << 30,
	}
	path, err := backend.emitCapacityRequest(source, "memory-pressure")
	if err != nil {
		t.Fatal(err)
	}
	read := func() elasticCapacityRequest {
		t.Helper()
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var request elasticCapacityRequest
		if err := json.Unmarshal(contents, &request); err != nil {
			t.Fatal(err)
		}
		return request
	}
	first := read()
	if first.Version != 1 || first.Operation != "acquire" || first.Nodes != 1 || first.MemoryBytesEach != source.MemoryTargetBytes || first.Architecture != "amd64" || first.RepositoryID != "shared-repository" || first.SourceNode != source.NodeID || first.Reason != "memory-pressure" || first.RequestID == "" || !first.Deadline.After(first.CreatedAt) {
		t.Fatalf("capacity request=%+v", first)
	}
	coalescedPath, err := backend.emitCapacityRequest(source, "node-drain")
	if err != nil {
		t.Fatal(err)
	}
	if coalescedPath != path {
		t.Fatalf("coalesced path=%q, want %q", coalescedPath, path)
	}
	if got := read(); got.RequestID != first.RequestID || got.Reason != first.Reason {
		t.Fatalf("coalesced request=%+v, want original ID and reason", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	newPath, err := backend.emitCapacityRequest(source, "node-drain")
	if err != nil {
		t.Fatal(err)
	}
	if newPath != path {
		t.Fatalf("replacement path=%q, want %q", newPath, path)
	}
	if got := read(); got.RequestID == first.RequestID || got.Reason != "node-drain" {
		t.Fatalf("replacement request=%+v, original=%+v", got, first)
	}
}

func TestElasticDrainIntentSurvivesRetryAndIsConsumedAfterCompletion(t *testing.T) {
	dataRoot := t.TempDir()
	first, err := beginElasticDrainIntent(dataRoot, "node-a", "node-b")
	if err != nil {
		t.Fatal(err)
	}
	if first.State != elasticDrainActive || first.Attempts != 1 || first.OperationID == "" {
		t.Fatalf("first intent=%+v", first)
	}
	retry, err := beginElasticDrainIntent(dataRoot, "node-a", "node-b")
	if err != nil {
		t.Fatal(err)
	}
	if retry.OperationID != first.OperationID || retry.Attempts != 2 {
		t.Fatalf("retry intent=%+v, first=%+v", retry, first)
	}
	retargeted, err := beginElasticDrainIntent(dataRoot, "node-a", "node-c")
	if err != nil || retargeted.OperationID != first.OperationID || retargeted.TargetNode != "node-c" || retargeted.Attempts != 3 {
		t.Fatalf("retargeted intent=(%+v, %v)", retargeted, err)
	}
	attemptErr := errors.New("target temporarily unavailable")
	if err := finishElasticDrainAttempt(dataRoot, "node-a", first.OperationID, attemptErr); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadElasticDrainIntent(dataRoot, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.State != elasticDrainActive || loaded.LastError != attemptErr.Error() || loaded.CompletedAt != nil {
		t.Fatalf("failed intent=%+v", loaded)
	}
	if err := finishElasticDrainAttempt(dataRoot, "node-a", first.OperationID, nil); err != nil {
		t.Fatal(err)
	}
	loaded, err = loadElasticDrainIntent(dataRoot, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.State != elasticDrainComplete || loaded.LastError != "" || loaded.CompletedAt == nil {
		t.Fatalf("completed intent=%+v", loaded)
	}
	if err := removeCompletedElasticDrainIntent(dataRoot, "node-a"); err != nil {
		t.Fatal(err)
	}
	loaded, err = loadElasticDrainIntent(dataRoot, "node-a")
	if err != nil || loaded != nil {
		t.Fatalf("consumed intent=(%+v, %v), want nil", loaded, err)
	}
}

// The times of a drain intent are its node's clock's, which may step back
// between the intent's creation and an update: every start of the node's
// daemon refused such an intent, "invalid durable drain intent".
func TestElasticDrainIntentTakesAClockThatSteppedBack(t *testing.T) {
	dataRoot := t.TempDir()
	first, err := beginElasticDrainIntent(dataRoot, "node-a", "node-b")
	if err != nil {
		t.Fatal(err)
	}
	path, err := elasticDrainIntentPath(dataRoot, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	stepped := *first
	stepped.UpdatedAt = first.CreatedAt.Add(-time.Hour)
	if err := writeDurableJSON(path, &stepped); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadElasticDrainIntent(dataRoot, "node-a")
	if err != nil || loaded == nil || loaded.OperationID != first.OperationID {
		t.Fatalf("an intent updated before its creation: (%+v, %v)", loaded, err)
	}
	if err := finishElasticDrainAttempt(dataRoot, "node-a", first.OperationID, nil); err != nil {
		t.Fatalf("finishing the drain: %v", err)
	}
}

func TestElasticCommandsTakeMutationLock(t *testing.T) {
	for _, args := range [][]string{{"migrate", "--node", "node-b", "demo@main"}, {"node", "stop", "--migrate-all", "node-a"}, {"node", "rebalance", "node-a"}} {
		if !daemonCommandNeedsMutationLock(args) {
			t.Errorf("%v does not take the mutation lock", args)
		}
	}
	if daemonCommandNeedsMutationLock([]string{"node", "ls", "--json"}) {
		t.Error("node ls unnecessarily takes the mutation lock")
	}
}

func TestPersistentFamilyRequiredRuntime(t *testing.T) {
	container := ttcbundle.ContainerInfo{
		NodeID: "node-a",
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", NodeID: "node-a", State: "created"},
			{ID: "cold", NodeID: "node-a", State: "dehydrated"},
			{ID: "remote", NodeID: "node-b", State: "running"},
		},
	}
	if persistentFamilyRequiredRuntime(container, "node-a") {
		t.Fatal("process-free local branches unexpectedly require a runtime")
	}
	if !persistentFamilyRequiredRuntime(container, "node-b") {
		t.Fatal("running remote branch did not require its node runtime")
	}
	container.Branches[0].State = "paused"
	if !persistentFamilyRequiredRuntime(container, "node-a") {
		t.Fatal("paused local branch did not require its runtime")
	}
}

func TestPendingDistributedTargetProtectsHiddenRuntime(t *testing.T) {
	container := ttcbundle.ContainerInfo{
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running"}},
		DistributedForkImports: map[string]ttcbundle.DistributedForkImport{
			"tx-migrate": {
				BranchID: "main", TargetNode: "node-b", SourceNode: "node-a",
				Migration: true, State: "paused",
			},
			"tx-fork": {
				BranchID: "child", TargetNode: "node-b", SourceNode: "node-a",
				Migration: false, State: "paused",
			},
		},
	}
	if !pendingDistributedTarget(container, "main", "node-b") {
		t.Fatal("hidden migration target was not protected on its target node")
	}
	if pendingDistributedTarget(container, "main", "node-a") {
		t.Fatal("hidden migration target protected the source node")
	}
	if !pendingDistributedTarget(container, "child", "node-b") {
		t.Fatal("ordinary remote fork target was not protected before publication")
	}
	container.DistributedForkImports = nil
	container.Branches = append(container.Branches, ttcbundle.BranchInfo{
		ID: "child", NodeID: "node-b", State: "running", DistributedForkTransactionID: "tx-fork",
	})
	if !pendingDistributedTarget(container, "child", "node-b") {
		t.Fatal("visible target was not protected before authority placement publication")
	}
}

func TestLocalFamilyStateNeeded(t *testing.T) {
	info := ttcbundle.ContainerInfo{NodeID: "node-a", Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running"}}}
	if localFamilyStateNeeded(info, "node-b") {
		t.Fatal("remote-only family retained node-local state")
	}
	info.Branches = append(info.Branches, ttcbundle.BranchInfo{ID: "child", NodeID: "node-b", State: "running"})
	if !localFamilyStateNeeded(info, "node-b") {
		t.Fatal("locally owned branch did not retain node-local state")
	}
	info.Branches = info.Branches[:1]
	info.DistributedForkImports = map[string]ttcbundle.DistributedForkImport{
		"tx": {BranchID: "child", TargetNode: "node-b"},
	}
	if !localFamilyStateNeeded(info, "node-b") {
		t.Fatal("provisional import did not retain node-local state")
	}
}

func TestPendingPublicationProtectsPhysicalContainer(t *testing.T) {
	intents := []ttcstorage.Intent{
		{Container: "physical-a", AuthorityContainer: "family", Branch: "transaction-a"},
		{Container: "physical-b", AuthorityContainer: "family", Branch: "transaction-b"},
	}
	for _, test := range []struct {
		container string
		want      bool
	}{{"physical-a", true}, {"physical-b", true}, {"family", false}, {"", false}} {
		if got := pendingPublicationProtectsContainer(intents, test.container); got != test.want {
			t.Errorf("pendingPublicationProtectsContainer(%q)=%t, want %t", test.container, got, test.want)
		}
	}
}

func TestElasticNodeMutationRoutesToSourceBeforeLock(t *testing.T) {
	for _, args := range [][]string{
		{"node", "stop", "--migrate-all", "node-a"},
		{"node", "stop", "--_local", "--dehydrate-all", "node-a"},
		{"node", "rebalance", "node-a"},
	} {
		owner, _, err := daemonCommandPlacementWithCatalog(t.TempDir(), nil, args)
		if err != nil {
			t.Fatalf("daemonCommandPlacementWithCatalog(%v): %v", args, err)
		}
		if owner != "node-a" {
			t.Errorf("daemonCommandPlacementWithCatalog(%v)=%q, want node-a", args, owner)
		}
	}
}

func TestSelectAdmissionNodeUsesCompatibleLeastLoadedCapacity(t *testing.T) {
	capabilities := func(node string) cluster.Capabilities {
		policy := ttcremote.DefaultPolicy()
		policy.PageSize = 4096
		return cluster.Capabilities{
			NodeID: node, ProtocolMin: 1, ProtocolMax: 1, BuildID: "test", Architecture: "amd64",
			CPUProfile: "portable", CPUFeatures: []string{"sse", "sse2"},
			BasePageSize: 4096, MaxTransferSize: 2 << 20, RepositoryID: "shared",
			Features:     []string{cluster.FeatureRemotePull, cluster.FeatureNetworkRecreate, cluster.FeatureFilesystemBranch, cluster.FeatureSharedMemorySnapshot},
			PagingPolicy: policy,
		}
	}
	now := time.Unix(7000, 0).UTC()
	record := func(node string, current, target, reserved uint64) cluster.NodeRecord {
		return cluster.NodeRecord{
			NodeID: node, Incarnation: "boot-" + node, State: cluster.NodeReady,
			Capabilities: capabilities(node), MemoryCurrentBytes: current, MemoryTargetBytes: target,
			IncomingReservedBytes: reserved, LeaseExpiresAt: now.Add(time.Minute),
		}
	}
	local := capabilities("node-a")
	incompatible := record("node-c", 1<<30, 8<<30, 0)
	incompatible.Capabilities.Architecture = "arm64"
	selected, err := selectAdmissionNode([]cluster.NodeRecord{
		record("node-a", 6<<30, 8<<30, 0),
		record("node-b", 2<<30, 8<<30, 1<<30),
		incompatible,
	}, local, now)
	if err != nil {
		t.Fatal(err)
	}
	if selected.NodeID != "node-b" {
		t.Fatalf("selected %q, want least-loaded compatible node-b", selected.NodeID)
	}
	full := record("node-b", 7<<30, 8<<30, 1<<30)
	if selected, err := selectAdmissionNode([]cluster.NodeRecord{full}, local, now); err == nil {
		t.Fatalf("selected full node %+v", selected)
	}
	selected, err = selectAdmissionNodeExcluding([]cluster.NodeRecord{
		record("node-a", 1<<30, 8<<30, 0),
		record("node-b", 2<<30, 8<<30, 0),
	}, local, now, map[string]struct{}{"node-a": {}})
	if err != nil {
		t.Fatal(err)
	}
	if selected.NodeID != "node-b" {
		t.Fatalf("selected excluded node %q, want node-b", selected.NodeID)
	}
	// A start or a rehydration goes to a node of its family, however loaded,
	// while one accepts it.
	family := map[string]struct{}{"node-b": {}}
	loaded := []cluster.NodeRecord{record("node-a", 1<<30, 8<<30, 0), record("node-b", 6<<30, 8<<30, 0)}
	if selected, err := selectAdmissionNodePreferring(loaded, local, now, nil, family); err != nil || selected.NodeID != "node-b" {
		t.Fatalf("selected (%q, %v), want the family's node-b", selected.NodeID, err)
	}
	if selected, err := selectAdmissionNodePreferring(loaded, local, now, nil, nil); err != nil || selected.NodeID != "node-a" {
		t.Fatalf("selected (%q, %v) for no family, want the least loaded node-a", selected.NodeID, err)
	}
	atTarget := []cluster.NodeRecord{record("node-a", 1<<30, 8<<30, 0), record("node-b", 8<<30, 8<<30, 0)}
	if selected, err := selectAdmissionNodePreferring(atTarget, local, now, nil, family); err != nil || selected.NodeID != "node-a" {
		t.Fatalf("selected (%q, %v) with the family's node at its target, want node-a", selected.NodeID, err)
	}
	if selected, err := selectAdmissionNodePreferring(loaded, local, now, family, family); err != nil || selected.NodeID != "node-a" {
		t.Fatalf("selected (%q, %v) with the family's node excluded, want node-a", selected.NodeID, err)
	}
	// A node judges by its own record whether it still accepts what an entry
	// daemon chose it for, as selection judged it.
	if err := nodeAdmissionRefusal(record("node-a", 1<<30, 8<<30, 0), now); err != nil {
		t.Fatalf("a ready node below its target refused: %v", err)
	}
	pressured := record("node-a", 1<<30, 8<<30, 0)
	pressured.State = cluster.NodePressured
	if err := nodeAdmissionRefusal(pressured, now); err == nil || !strings.Contains(err.Error(), "state=pressured") {
		t.Fatalf("a pressured node: %v", err)
	}
	if err := nodeAdmissionRefusal(record("node-a", 7<<30, 8<<30, 1<<30), now); err == nil || !strings.Contains(err.Error(), "memory target") {
		t.Fatalf("a node at its target with what it reserved: %v", err)
	}
	if err := nodeAdmissionRefusal(record("node-a", 1<<30, 8<<30, 0), now.Add(2*time.Minute)); err == nil {
		t.Fatal("a node whose lease expired accepted")
	}
}

func TestParseDistributedFamilyMutation(t *testing.T) {
	for _, test := range []struct {
		args    []string
		prefix  []string
		targets []string
		handle  bool
	}{
		{args: []string{"rm", "-fv", "demo"}, prefix: []string{"rm", "-fv"}, targets: []string{"demo"}, handle: true},
		{args: []string{"stop", "--time", "2", "demo", "peer@main"}, prefix: []string{"stop", "--time", "2"}, targets: []string{"demo", "peer@main"}, handle: true},
		{args: []string{"dehydrate", "demo"}, prefix: []string{"dehydrate"}, targets: []string{"demo"}, handle: true},
		{args: []string{"stop", "demo@main"}, prefix: []string{"stop"}, targets: []string{"demo@main"}, handle: true},
		{args: []string{"stop", "-s", "USR1", "--signal=HUP", "-t", "1", "demo"}, prefix: []string{"stop", "-s", "USR1", "--signal=HUP", "-t", "1"}, targets: []string{"demo"}, handle: true},
		{args: []string{"pause", "demo"}, handle: false},
		{args: []string{"rm", "--unknown", "demo"}, handle: false},
	} {
		got, ok := parseDistributedFamilyMutation(test.args)
		if ok != test.handle {
			t.Errorf("parseDistributedFamilyMutation(%v) handled=%v, want %v", test.args, ok, test.handle)
			continue
		}
		if ok && (!slices.Equal(got.prefix, test.prefix) || !slices.Equal(got.targets, test.targets)) {
			t.Errorf("parseDistributedFamilyMutation(%v)=%+v, want prefix=%v targets=%v", test.args, got, test.prefix, test.targets)
		}
		if ok && got.removeVolumes != slices.Contains(test.args, "-fv") {
			t.Errorf("parseDistributedFamilyMutation(%v) removeVolumes=%t", test.args, got.removeVolumes)
		}
	}
	mutation, ok := parseDistributedFamilyMutation([]string{"rm", "-fv", "demo"})
	if !ok || !slices.Equal(mutation.branchPrefix(), []string{"rm", "-f"}) {
		t.Fatalf("distributed branch removal prefix=%v, want [rm -f]", mutation.branchPrefix())
	}
	first := distributedChildRequestID("parent", 2, []string{"stop", "demo@main"})
	if err := validateDaemonRequestID(first); err != nil {
		t.Fatalf("child request ID %q is not a valid daemon mutation ID: %v", first, err)
	}
	if second := distributedChildRequestID("parent", 2, []string{"stop", "demo@main"}); first != second {
		t.Fatalf("child request ID is not deterministic: %q != %q", first, second)
	}
	if other := distributedChildRequestID("parent", 3, []string{"stop", "demo@main"}); first == other {
		t.Fatalf("different child operations collided at %q", first)
	}
}

func TestDistributedMutationSourceTransactions(t *testing.T) {
	transaction := func(id, sourceNode, sourceBranch, targetBranch string, state cluster.TransactionState, needed, migration bool) cluster.Transaction {
		return cluster.Transaction{
			Identity: cluster.ForkIdentity{
				TransactionID: id, SourceNodeID: sourceNode, SourceContainer: "family-id", SourceBranch: sourceBranch,
				TargetContainer: "family-id", TargetBranch: id, TargetVisibleBranch: targetBranch, Migration: migration,
			},
			State: state, SourceNeeded: needed, SourceIncarnation: sourceNode + "-incarnation",
		}
	}
	transactions := []cluster.Transaction{
		transaction("incoming", "node-a", "main", "child", cluster.TransactionPublished, true, false),
		transaction("outgoing", "node-b", "child", "grandchild", cluster.TransactionDraining, true, false),
		transaction("active-migration", "node-e", "child", "child", cluster.TransactionPublished, true, true),
		transaction("independent-fork", "node-c", "main", "old", cluster.TransactionIndependent, false, false),
		transaction("independent-migration", "node-d", "main", "moved", cluster.TransactionIndependent, false, true),
	}
	info := ttcbundle.ContainerInfo{ID: "family-id"}
	all := distributedMutationSourceTransactions(transactions, info, "", nil)
	if len(all) != 4 {
		t.Fatalf("family settlement nodes=%v, want node-a, node-b, node-d, and node-e", all)
	}
	if _, ok := all["node-a"]["incoming"]; !ok {
		t.Fatalf("family settlement omitted incoming transaction: %v", all)
	}
	if _, ok := all["node-b"]["outgoing"]; !ok {
		t.Fatalf("family settlement omitted outgoing transaction: %v", all)
	}
	if _, ok := all["node-d"]["independent-migration"]; !ok {
		t.Fatalf("family settlement omitted independent migration cleanup: %v", all)
	}
	retired := distributedMutationSourceTransactions(transactions, info, "", map[string]string{
		"node-d": "node-d-incarnation",
		"node-e": "node-e-incarnation",
	})
	if _, ok := retired["node-d"]; ok {
		t.Fatalf("cleanly retired independent migration still requires its removed source: %v", retired)
	}
	if _, ok := retired["node-e"]["active-migration"]; !ok {
		t.Fatalf("retirement record hid an active source dependency: %v", retired)
	}
	// The source restarted as a new incarnation, which then retired: what
	// the old one held, its clean stop released, and the node, retired, takes
	// no requests. Settling there failed for good, "cluster target node ...
	// is not registered", and the family could not be stopped or removed.
	replaced := distributedMutationSourceTransactions(transactions, info, "", map[string]string{
		"node-d": "replacement-incarnation",
	})
	if _, ok := replaced["node-d"]; ok {
		t.Fatalf("a migration of a retired node's replaced incarnation still requires its source: %v", replaced)
	}
	child := distributedMutationSourceTransactions(transactions, info, "child", nil)
	if len(child) != 3 {
		t.Fatalf("branch settlement nodes=%v, want incoming, outgoing, and active migration sources", child)
	}
	if got := distributedMutationSourceTransactions(transactions, ttcbundle.ContainerInfo{ID: "other"}, "", nil); len(got) != 0 {
		t.Fatalf("unrelated family selected transactions: %v", got)
	}
	settle, cancel, discard, _ := distributedRemovalSourceTransactions(transactions, nil, info, "")
	if len(settle) != 1 || len(cancel) != 2 || len(discard) != 2 {
		t.Fatalf("removal transaction split settle=%v cancel=%v discard=%v", settle, cancel, discard)
	}
	if _, ok := cancel["node-a"]["incoming"]; !ok {
		t.Fatalf("family removal would materialize obsolete incoming fork: %v", cancel)
	}
	if _, ok := cancel["node-b"]["outgoing"]; !ok {
		t.Fatalf("family removal would materialize obsolete outgoing fork: %v", cancel)
	}
	if _, ok := discard["node-d"]["independent-migration"]; !ok {
		t.Fatalf("removal did not defer independent migration to discard postflight: %v", discard)
	}
	if _, ok := discard["node-e"]["active-migration"]; !ok {
		t.Fatalf("removal omitted active migration from discard postflight: %v", discard)
	}
	if _, ok := settle["node-d"]; ok {
		t.Fatalf("removal would publish an obsolete independent migration: %v", settle)
	}
	branchSettle, branchCancel, _, _ := distributedRemovalSourceTransactions(transactions, nil, info, "child")
	if _, ok := branchCancel["node-a"]["incoming"]; !ok {
		t.Fatalf("target branch removal did not cancel its incoming fork: %v", branchCancel)
	}
	if _, ok := branchSettle["node-b"]["outgoing"]; !ok {
		t.Fatalf("source branch removal did not preserve its surviving child: %v", branchSettle)
	}
	sharedRuntime := []cluster.PlacementRecord{
		{FamilyID: "family-id", BranchID: "child", PhysicalContainer: "fork-runtime", PhysicalBranch: "child", OwnerNode: "node-a"},
		{FamilyID: "family-id", BranchID: "sibling", PhysicalContainer: "fork-runtime", PhysicalBranch: "sibling", OwnerNode: "node-a"},
	}
	sharedTransactions := append([]cluster.Transaction(nil), transactions...)
	sharedTransactions[0].Identity.TargetNodeID = "node-a"
	sharedSettle, sharedCancel, _, _ := distributedRemovalSourceTransactions(sharedTransactions, sharedRuntime, info, "child")
	if _, ok := sharedSettle["node-a"]["incoming"]; !ok {
		t.Fatalf("shared physical descendant did not retain its source handoff: settle=%v cancel=%v", sharedSettle, sharedCancel)
	}
	if _, ok := sharedCancel["node-a"]["incoming"]; ok {
		t.Fatalf("shared physical descendant allowed target-family cancellation: %v", sharedCancel)
	}

	// Rename leaves immutable transaction identities untouched. Reusing the
	// old branch name must not associate the new placement with the migration
	// that now backs the renamed branch.
	oldMigration := transaction("old-migration", "node-a", "remote", "remote", cluster.TransactionIndependent, false, true)
	newFork := transaction("new-fork", "node-a", "main", "remote", cluster.TransactionPublished, true, false)
	newFork.Identity.TargetNodeID = "node-b"
	renameReusePlacements := []cluster.PlacementRecord{
		{FamilyID: "family-id", BranchID: "moved", PhysicalContainer: "old-runtime", OwnerNode: "node-b", LastOperationID: "old-migration"},
		{FamilyID: "family-id", BranchID: "remote", PhysicalContainer: "new-runtime", OwnerNode: "node-b", OperationID: "new-fork"},
	}
	_, reusedCancel, reusedDiscard, _ := distributedRemovalSourceTransactions([]cluster.Transaction{oldMigration, newFork}, renameReusePlacements, info, "remote")
	if _, ok := reusedCancel["node-a"]["new-fork"]; !ok {
		t.Fatalf("reused branch removal did not select its current fork: %v", reusedCancel)
	}
	if _, ok := reusedDiscard["node-a"]["old-migration"]; ok {
		t.Fatalf("reused branch removal selected renamed migration history: %v", reusedDiscard)
	}
	if got := distributedTransactionLogicalBranch(oldMigration, renameReusePlacements); got != "moved" {
		t.Fatalf("renamed migration resolves to %q, want moved", got)
	}

	// Target cleanup happens before the cancellation CAS. Recovery must keep
	// selecting metadata-only removal after the transaction becomes terminal,
	// including when the public branch was renamed in the meantime.
	canceledFork := transaction("canceled-fork", "node-a", "main", "child", cluster.TransactionCanceled, false, false)
	canceledFork.Identity.TargetNodeID = "node-b"
	canceledPlacements := []cluster.PlacementRecord{{
		FamilyID: "family-id", BranchID: "renamed-child", OwnerNode: "node-b",
		PhysicalContainer: "fork-runtime", LastOperationID: "canceled-fork",
	}}
	_, recoveredCancel, _, _ := distributedRemovalSourceTransactions([]cluster.Transaction{canceledFork}, canceledPlacements, info, "renamed-child")
	if _, ok := recoveredCancel["node-a"]["canceled-fork"]; !ok {
		t.Fatalf("terminal canceled target did not retain metadata-only removal: %v", recoveredCancel)
	}

	corruptedPlacements := []cluster.PlacementRecord{
		{FamilyID: "family-id", BranchID: "child", State: cluster.PlacementCorrupted},
		{FamilyID: "family-id", BranchID: "grandchild", State: cluster.PlacementRunning},
	}
	corruptSettle, corruptCancel, corruptDiscard, _ := distributedRemovalSourceTransactions(transactions, corruptedPlacements, info, "child")
	if _, ok := corruptCancel["node-a"]; ok {
		t.Fatalf("corrupted target removal attempted remote cancellation: %v", corruptCancel)
	}
	if _, ok := corruptSettle["node-b"]["outgoing"]; !ok {
		t.Fatalf("corrupted source removal did not preserve a healthy child: %v", corruptSettle)
	}
	if _, ok := corruptDiscard["node-e"]["active-migration"]; ok {
		t.Fatalf("corrupted migration target retained physical cleanup: %v", corruptDiscard)
	}

	// A committed migration whose branch is removed with its target's runtime
	// is canceled after the target instead of drained into it; one whose
	// target runtime a surviving branch shares is still drained.
	committed := transaction("committed-migration", "node-f", "moved", "moved", cluster.TransactionDraining, true, true)
	committed.OwnershipCommitted = true
	committed.Identity.TargetNodeID = "node-g"
	committed.TargetPhysicalContainer = "move-runtime"
	movedPlacements := []cluster.PlacementRecord{
		{FamilyID: "family-id", BranchID: "moved", PhysicalContainer: "move-runtime", OwnerNode: "node-g", LastOperationID: "committed-migration"},
	}
	abortSettle, _, abortDiscard, abort := distributedRemovalSourceTransactions([]cluster.Transaction{committed}, movedPlacements, info, "moved")
	if _, ok := abort["node-f"]["committed-migration"]; !ok || len(abortSettle) != 0 || len(abortDiscard) != 0 {
		t.Fatalf("removing a migrated branch: settle=%v discard=%v abort=%v, want it aborted", abortSettle, abortDiscard, abort)
	}
	sharedMoved := append(movedPlacements, cluster.PlacementRecord{FamilyID: "family-id", BranchID: "local-fork", PhysicalContainer: "move-runtime", OwnerNode: "node-g"})
	keptSettle, _, _, keptAbort := distributedRemovalSourceTransactions([]cluster.Transaction{committed}, sharedMoved, info, "moved")
	if _, ok := keptSettle["node-f"]["committed-migration"]; !ok || len(keptAbort) != 0 {
		t.Fatalf("a migration a surviving branch reads was aborted: settle=%v abort=%v", keptSettle, keptAbort)
	}
}

// A remote fork's publication places its branch without naming the fork in
// the placement. Removing the branch before the fork has finished cancels the
// fork, which deletes the branch's runtime; the removal then removes the
// branch from the authority only, if the fork's runtime still holds it.
func TestUnfinishedRemoteForkHoldsThePlacementItPublished(t *testing.T) {
	fork := cluster.Transaction{
		Identity: cluster.ForkIdentity{
			TransactionID: "fork-1", SourceNodeID: "node-a", SourceContainer: "family-id", SourceBranch: "main",
			TargetNodeID: "node-b", TargetContainer: "family-id", TargetBranch: "fork-1", TargetVisibleBranch: "child",
		},
		State: cluster.TransactionPublished, SourceNeeded: true,
	}
	canceled := fork
	canceled.State = cluster.TransactionCanceled
	published := cluster.PlacementRecord{FamilyID: "family-id", BranchID: "child", PhysicalContainer: "fork-1", PhysicalBranch: "child", OwnerNode: "node-b"}
	imported := published
	imported.PhysicalContainer = "family-runtime"
	migrating := published
	migrating.OperationID = "migration"
	migrated := published
	migrated.OwnerNode, migrated.PhysicalContainer, migrated.LastOperationID = "node-c", "migration", "migration"
	recovered := published
	recovered.LastOperationID = "migration"
	for _, test := range []struct {
		name      string
		tx        cluster.Transaction
		placement cluster.PlacementRecord
		want      bool
	}{
		{"in a runtime of its own", fork, published, true},
		{"canceled, in a runtime of its own", canceled, published, true},
		{"imported into the family's runtime", fork, imported, true},
		{"canceled, a branch of its name in the family's runtime", canceled, imported, false},
		{"migrating", fork, migrating, false},
		{"migrated on", fork, migrated, false},
		{"after a failed migration", fork, recovered, true},
	} {
		if got := transactionOwnsCurrentPlacement(test.tx, []cluster.PlacementRecord{test.placement}); got != test.want {
			t.Errorf("%s: transactionOwnsCurrentPlacement = %t, want %t", test.name, got, test.want)
		}
	}
	// Removing the whole family also removes a branch forked from the
	// fork's target on its node, through the runtime they share, which
	// canceling the fork would delete: the fork is finished instead.
	info := ttcbundle.ContainerInfo{ID: "family-id"}
	if _, cancel, _, _ := distributedRemovalSourceTransactions([]cluster.Transaction{fork}, []cluster.PlacementRecord{published}, info, ""); len(cancel["node-a"]) != 1 {
		t.Fatalf("removing the family did not cancel its unfinished fork: %v", cancel)
	}
	descendant := published
	descendant.BranchID, descendant.PhysicalBranch = "grandchild", "grandchild"
	settle, cancel, _, _ := distributedRemovalSourceTransactions([]cluster.Transaction{fork}, []cluster.PlacementRecord{published, descendant}, info, "")
	if _, ok := settle["node-a"]["fork-1"]; !ok || len(cancel) != 0 {
		t.Fatalf("removing a family whose fork's runtime runs another branch: settle=%v cancel=%v, want the fork finished", settle, cancel)
	}
}

func TestOrderFamilyRemovalPlacementsTreatsEmptyPhysicalContainerAsCanonical(t *testing.T) {
	records := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "migrated", PhysicalContainer: "family", PhysicalBranch: "migration-private", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "", PhysicalBranch: "", State: cluster.PlacementCorrupted},
		{FamilyID: "family", BranchID: "remote", PhysicalContainer: "fork-runtime", PhysicalBranch: "remote", State: cluster.PlacementRunning},
	}
	orderFamilyRemovalPlacements(records, "family")
	if got := records[len(records)-1].BranchID; got != "main" {
		t.Fatalf("final removal branch=%q, want canonical main", got)
	}
}

// A family's removal removes the branches in its canonical container last,
// one after another, so that their node removes them in one command, after
// the branches of other containers.
func TestOrderFamilyRemovalPlacementsRemovesTheCanonicalContainerTogether(t *testing.T) {
	records := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "a", PhysicalContainer: "family", PhysicalBranch: "a", OwnerNode: "n2"},
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main", OwnerNode: "n2"},
		{FamilyID: "family", BranchID: "remote", PhysicalContainer: "fork-runtime", PhysicalBranch: "remote", OwnerNode: "n3"},
		{FamilyID: "family", BranchID: "z", PhysicalContainer: "family", PhysicalBranch: "z", OwnerNode: "n2"},
		{FamilyID: "family", BranchID: "zremote", PhysicalContainer: "fork-runtime", PhysicalBranch: "zremote", OwnerNode: "n3"},
	}
	orderFamilyRemovalPlacements(records, "family")
	var got []string
	for _, record := range records {
		got = append(got, record.BranchID)
	}
	if want := []string{"remote", "zremote", "main", "z", "a"}; !slices.Equal(got, want) {
		t.Fatalf("removal order %v, want %v", got, want)
	}
}

func TestFilesystemAccountingDefersZeroByteMetadataDependency(t *testing.T) {
	branch := ttcbundle.BranchInfo{DistributedForkTransactionID: "fork-1"}
	if !deferFilesystemAccounting(branch, map[string]bool{"fork-1": true}) {
		t.Fatal("zero-byte volatile filesystem dependency was treated as independent")
	}
	if deferFilesystemAccounting(branch, map[string]bool{"fork-1": false}) {
		t.Fatal("independent filesystem remained deferred")
	}
	branch.DependentFilesystemBytes = 1
	if !deferFilesystemAccounting(branch, nil) {
		t.Fatal("nonzero filesystem dependency was not deferred")
	}
}

func TestRunRenameNamesTheBranchAfterItsNewName(t *testing.T) {
	backend := &fakeBackend{}
	var out bytes.Buffer
	if err := runRename([]string{"demo@try-a", "main"}, &out, backend); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if len(backend.renamed) != 1 || backend.renamed[0] != "demo@try-a->main" {
		t.Fatalf("backend saw %v", backend.renamed)
	}
	if got := strings.TrimSpace(out.String()); got != "demo@main" {
		t.Fatalf("printed %q, want the branch under its new name", got)
	}
	if err := runRename([]string{"demo@try-a"}, &out, backend); err == nil {
		t.Fatal("a rename with no new name was accepted")
	}
}

func TestReconcileStandaloneMemoryGraphReclaimsCrashResidue(t *testing.T) {
	root := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(root, "catalog", "snapshot-graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	rootObject, err := graph.CreateObject(origin, "memory/crash/root-pin", ttcsnapshot.ObjectKindMetadata, []byte("root"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.SetRoot("memory/crash/resource-0000", rootObject); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("memory/crash/root-pin"); err != nil {
		t.Fatal(err)
	}
	if _, err := graph.CreateObject(origin, "memory/crash/construction-pin", ttcsnapshot.ObjectKindMetadata, []byte("partial"), nil); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{dataRoot: root, localRoot: root, snapshotGraph: graph, snapshotData: data}
	if err := backend.reconcileStandaloneMemoryGraph(); err != nil {
		t.Fatal(err)
	}
	stats := graph.Stats()
	if stats.Snapshots != 0 || stats.Objects != 0 || stats.Roots != 0 || stats.Pins != 0 || stats.Reclaiming != 0 {
		t.Fatalf("graph after reconciliation = %+v, want empty", stats)
	}
	if got := graph.JournalBytes(); got > 1024 {
		t.Fatalf("compacted journal has %d bytes, want at most 1024", got)
	}
}

func TestReconcileStandaloneMemoryGraphRetainsRuntimeBacking(t *testing.T) {
	root := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(root, "catalog", "snapshot-graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	object, err := graph.CreateObject(origin, "memory/runtime/pin", ttcsnapshot.ObjectKindMemoryNode, []byte("root"), nil)
	if err != nil {
		t.Fatal(err)
	}
	const rootName = "memory/runtime/resource-0000"
	if err := graph.SetRoot(rootName, object); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("memory/runtime/pin"); err != nil {
		t.Fatal(err)
	}
	containerDir := filepath.Join(root, "containers", "container-id")
	if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "container-id", Name: "example", BundleDir: filepath.Join(containerDir, "bundle"), State: "exited", CreatedAt: time.Now(), LiveForkEligible: true,
		Branches: []ttcbundle.BranchInfo{{ID: "main", FilesystemBranch: "main", State: "exited", StorageState: "local", CreatedAt: time.Now()}},
		RuntimeMemoryBackings: []ttcbundle.RuntimeMemoryBacking{{
			ID: "runtime-1", SnapshotID: uint64(origin), MemoryRoots: []string{rootName}, MemoryRootObjects: []string{object.String()},
		}},
	}
	encoded, err := json.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "container.json"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{dataRoot: root, localRoot: root, snapshotGraph: graph, snapshotData: data}
	if err := backend.reconcileStandaloneMemoryGraph(); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.Root(rootName); !ok {
		t.Fatal("runtime backing root was reclaimed")
	}
	if err := backend.containerStore().RemoveRuntimeMemoryBacking("example", "runtime-1"); err != nil {
		t.Fatal(err)
	}
	if err := backend.reconcileStandaloneMemoryGraph(); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.Root(rootName); ok {
		t.Fatal("retired runtime backing root was retained")
	}
}

// A cluster node releases the runtime memory backings it parked, and no
// other node's. Once it has read the records of its containers for an earlier
// daemon's, it reads only those of the containers whose backings it parks.
func TestClusterReleasesOnlyItsParkedRuntimeMemoryBackings(t *testing.T) {
	dir := t.TempDir()
	shared, local := filepath.Join(dir, "shared"), filepath.Join(dir, "local")
	graph, err := ttcsnapshot.Open(filepath.Join(local, "catalog", "snapshot-graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(local, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	root := func(name string) ttcsnapshot.ObjectID {
		t.Helper()
		object, err := graph.CreateObject(origin, name+"/pin", ttcsnapshot.ObjectKindMemoryNode, []byte(name), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.SetRoot(name, object); err != nil {
			t.Fatal(err)
		}
		if err := graph.DeletePin(name + "/pin"); err != nil {
			t.Fatal(err)
		}
		return object
	}
	write := func(id string, backings ...ttcbundle.RuntimeMemoryBacking) {
		t.Helper()
		containerDir := filepath.Join(shared, "containers", id)
		if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(local, "containers", id), 0700); err != nil {
			t.Fatal(err)
		}
		info := ttcbundle.ContainerInfo{
			ID: id, Name: id, BundleDir: filepath.Join(containerDir, "bundle"), State: "running", CreatedAt: time.Now(), LiveForkEligible: true,
			Branches:              []ttcbundle.BranchInfo{{ID: "main", NodeID: "n1", FilesystemBranch: "main", State: "running", StorageState: "local", CreatedAt: time.Now()}},
			RuntimeMemoryBackings: backings,
		}
		encoded, err := json.Marshal(&info)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(containerDir, "container.json"), encoded, 0600); err != nil {
			t.Fatal(err)
		}
	}
	backings := func(id string) int {
		t.Helper()
		info, err := ttcbundle.Store{Root: shared}.LoadContainer(id)
		if err != nil {
			t.Fatal(err)
		}
		return len(info.RuntimeMemoryBackings)
	}
	ours := root("memory/runtime/ours")
	write("family", ttcbundle.RuntimeMemoryBacking{ID: "runtime-1", SnapshotID: uint64(origin), MemoryRoots: []string{"memory/runtime/ours"}, MemoryRootObjects: []string{ours.String()}})
	// Parked by another node, whose graph holds its roots.
	write("elsewhere", ttcbundle.RuntimeMemoryBacking{ID: "runtime-2", SnapshotID: uint64(origin), MemoryRoots: []string{"memory/runtime/theirs"}, MemoryRootObjects: []string{ours.String()}})
	runsc := filepath.Join(dir, "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\nfor a; do [ \"$a\" = list ] && { echo '[]'; exit 0; }; done\necho \"unexpected: $*\" >&2\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	source := &distributedSourceRuntime{}
	b := &runtimeBackend{root: filepath.Join(dir, "runtime"), runsc: runsc, dataRoot: shared, localRoot: local, nodeID: "n1", distributedSource: source, snapshotGraph: graph, snapshotData: data}
	if err := b.reconcileConsumedMemoryBacking(); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.Root("memory/runtime/ours"); ok {
		t.Error("this node's parked backing was not released")
	}
	if got := backings("family"); got != 0 {
		t.Errorf("family has %d backings, want its own released", got)
	}
	if got := backings("elsewhere"); got != 1 {
		t.Errorf("another node's parked backing was released: %d left", got)
	}

	// A pass with nothing parked reads no record.
	if err := os.WriteFile(filepath.Join(shared, "containers", "elsewhere", "container.json"), []byte("not a record"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.reconcileConsumedMemoryBacking(); err != nil {
		t.Fatalf("a pass with nothing parked read a record: %v", err)
	}

	// Nor does it but for what it parks since.
	again := root("memory/runtime/again")
	write("family", ttcbundle.RuntimeMemoryBacking{ID: "runtime-3", SnapshotID: uint64(origin), MemoryRoots: []string{"memory/runtime/again"}, MemoryRootObjects: []string{again.String()}})
	source.noteParked("family")
	if err := b.reconcileConsumedMemoryBacking(); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.Root("memory/runtime/again"); ok {
		t.Error("a backing parked since was not released")
	}
	if got := backings("family"); got != 0 {
		t.Errorf("family has %d backings, want them released", got)
	}
}

// A cluster node has the Sentry of each family it runs free the restored
// memory no branch uses any more, as a standalone daemon does, through every
// running or paused branch, past one that cannot answer; it prunes no image.
func TestClusterNodeFreesUnusedRestoredMemory(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	runsc := filepath.Join(dir, "runsc")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\ncase \"$*\" in\n" +
		"*\" list --format=json --sandbox\") echo '[{\"id\":\"a\",\"pid\":10,\"status\":\"running\"},{\"id\":\"b\",\"pid\":11,\"status\":\"paused\"},{\"id\":\"c\",\"pid\":-1,\"status\":\"stopped\"}]';;\n" +
		"*\" timetravel a branches\") echo '[{\"ID\":\"f\",\"State\":\"paused\"},{\"ID\":\"g\",\"State\":\"exited\"},{\"ID\":\"gone\",\"State\":\"running\"},{\"ID\":\"main\",\"State\":\"running\"},{\"ID\":\"x\",\"State\":\"dehydrated\"}]';;\n" +
		"*\" timetravel b branches\") echo '[{\"ID\":\"main\",\"State\":\"paused\"}]';;\n" +
		"*\" timetravel c branches\") echo 'sandbox is not running' >&2; exit 1;;\n" +
		"*\" timetravel a reclaim-image-chunks gone\") echo 'branch \"gone\" is destroying' >&2; exit 1;;\n" +
		"*\" reclaim-image-chunks \"*) echo '[]';;\n" +
		"*) echo \"unexpected: $*\" >&2; exit 2;;\nesac\n"
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	b := &runtimeBackend{root: filepath.Join(dir, "runtime"), runsc: runsc, nodeID: "n1", stderr: &stderr}
	b.reclaimUnusedRestoredMemory()
	output, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var reclaimed []string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if strings.Contains(line, "reclaim-image-chunks") {
			reclaimed = append(reclaimed, line[strings.Index(line, "timetravel"):])
		}
	}
	want := []string{
		"timetravel a reclaim-image-chunks f",
		"timetravel a reclaim-image-chunks gone",
		"timetravel a reclaim-image-chunks main",
		"timetravel b reclaim-image-chunks main",
	}
	if !slices.Equal(reclaimed, want) {
		t.Errorf("reclaimed through %q, want %q", reclaimed, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("warned %q", stderr.String())
	}
}

// The reconciliation of volatile origins runs under the lifecycle lock, so it
// must not wait for an origin's lock: a publication holds its origin's lock
// while it waits for the handoff gate, which a capture holds while it waits
// for the lifecycle lock. It passes over an origin whose lock is held.
func TestOriginCleanupPassesOverALockedOrigin(t *testing.T) {
	graph, err := ttcsnapshot.Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	empty, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	source := &distributedSourceRuntime{authority: &cluster.AuthorityCatalog{}, incarnation: "incarnation-1"}
	b := &runtimeBackend{nodeID: "n1", distributedSource: source, snapshotGraph: graph}
	unlock := source.lockSnapshotOrigin(empty)
	defer unlock()
	type result struct {
		abandoned int
		err       error
	}
	done := make(chan result, 2)
	go func() {
		abandoned, err := b.abandonEmptyVolatileMemoryOrigins()
		done <- result{abandoned, err}
	}()
	go func() { done <- result{0, b.abandonStaleOrigin("n1", uint64(empty))} }()
	for range 2 {
		select {
		case got := <-done:
			if got.err != nil || got.abandoned != 0 {
				t.Fatalf("cleanup of a locked origin: abandoned %d, %v", got.abandoned, got.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the origin cleanup waited for an origin's lock")
		}
	}
}

// A removal ends with the node's reconciliation of its volatile origins,
// which reads every repository of the node. One the node could not read
// failed the removal after its branch's memory and filesystems were gone,
// and left the branch recorded without them. The removal finishes, and the
// node's maintenance tries the reconciliation again.
func TestRemovalLeavesAFailedOriginReconciliationToTheNode(t *testing.T) {
	// No node catalog: renewing the node's authority, the reconciliation's
	// first step, fails.
	source := &distributedSourceRuntime{authority: &cluster.AuthorityCatalog{}, incarnation: "incarnation-1"}
	var stderr bytes.Buffer
	b := &runtimeBackend{nodeID: "n1", distributedSource: source, stderr: &stderr}
	if err := b.removingBranches(func() error {
		b.removals.originsDue = true
		return nil
	}); err != nil {
		t.Fatalf("removal failed on the node's origin reconciliation: %v", err)
	}
	if !source.reconcileOrigins.Load() {
		t.Fatal("the failed reconciliation was not left to the node's maintenance")
	}
	if !strings.Contains(stderr.String(), "reconciling snapshot providers") {
		t.Fatalf("the removal did not warn of the failed reconciliation: %q", stderr.String())
	}
}

// The origin reconciliation takes the locks of all the stale origins it
// found before it looks at the repositories again: origins that share a lock
// are all taken with it, once, and those whose lock is held are passed over.
func TestTryLockSnapshotOrigins(t *testing.T) {
	source := &distributedSourceRuntime{}
	stripes := uint64(len(source.originLocks))
	releaseBusy := source.lockSnapshotOrigin(ttcsnapshot.SnapshotID(3))
	locked, unlock := source.tryLockSnapshotOrigins([]uint64{1, 1 + stripes, 3, 2})
	if want := []uint64{1, 1 + stripes, 2}; !slices.Equal(locked, want) {
		t.Fatalf("tryLockSnapshotOrigins locked %v, want %v", locked, want)
	}
	if release, ok := source.tryLockSnapshotOrigin(ttcsnapshot.SnapshotID(1)); ok {
		release()
		t.Fatal("an origin's lock was free while the reconciliation held it")
	}
	unlock()
	releaseBusy()
	for _, origin := range []uint64{1, 2, 3} {
		release, ok := source.tryLockSnapshotOrigin(ttcsnapshot.SnapshotID(origin))
		if !ok {
			t.Fatalf("origin %d's lock is still held", origin)
		}
		release()
	}
}

func TestDistributedGraphHandoffRequiresLiveRuntime(t *testing.T) {
	for _, test := range []struct {
		name   string
		branch ttcbundle.BranchInfo
		want   bool
	}{
		{name: "running-dependent", branch: ttcbundle.BranchInfo{State: "running", DependentMemoryBytes: 4096}, want: true},
		{name: "paused-roots", branch: ttcbundle.BranchInfo{State: "paused", SnapshotID: 17, MemoryRootObjects: []string{"0000000000000011-03-0000000000000001"}}, want: true},
		{name: "running-independent", branch: ttcbundle.BranchInfo{State: "running"}},
		{name: "dehydrating", branch: ttcbundle.BranchInfo{State: "dehydrating"}},
		{name: "dehydrated", branch: ttcbundle.BranchInfo{State: "dehydrated", Unplaced: true}},
		{name: "exited", branch: ttcbundle.BranchInfo{State: "exited"}},
		{name: "unplaced-running", branch: ttcbundle.BranchInfo{State: "running", Unplaced: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := distributedGraphHandoffHasLiveRuntime(test.branch); got != test.want {
				t.Fatalf("distributedGraphHandoffHasLiveRuntime(%+v)=%t, want %t", test.branch, got, test.want)
			}
		})
	}
}

func TestReconcileInterruptedMemoryGraphSealsOnlyReferencedResidue(t *testing.T) {
	root := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(root, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()

	interrupted, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	child, err := graph.CreateObject(interrupted, "capture/construction-child", ttcsnapshot.ObjectKindMetadata, []byte("child"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.SetRoot("capture/partial-root", child); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("capture/construction-child"); err != nil {
		t.Fatal(err)
	}

	completed, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	parent, err := graph.CreateObject(completed, "capture/completed-parent", ttcsnapshot.ObjectKindMetadata, []byte("parent"), []ttcsnapshot.Edge{{Slot: 0, Child: child}})
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.SetRoot("branch/completed-root", parent); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("capture/completed-parent"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(completed, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}

	empty, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	dead, err := graph.CreateObject(empty, "capture/dead", ttcsnapshot.ObjectKindMetadata, []byte("dead"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.SetRoot("capture/dead-root", dead); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("capture/dead"); err != nil {
		t.Fatal(err)
	}

	if err := reconcileInterruptedMemoryGraph(graph, data, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.Root("capture/partial-root"); ok {
		t.Fatal("interrupted construction root survived reconciliation")
	}
	if _, ok := graph.Root("capture/dead-root"); ok {
		t.Fatal("unreferenced construction root survived reconciliation")
	}
	if got, ok := graph.Root("branch/completed-root"); !ok || got != parent {
		t.Fatalf("completed root = %v, %t; want %v", got, ok, parent)
	}
	if record, ok := graph.Snapshot(interrupted); !ok || record.State != ttcsnapshot.SnapshotSealedVolatile {
		t.Fatalf("referenced interrupted snapshot = %+v, %t; want sealed volatile", record, ok)
	}
	if objects, err := graph.SnapshotObjects(empty); err != nil || len(objects) != 0 {
		t.Fatalf("empty interrupted snapshot objects = %v, %v; want none", objects, err)
	}
}

func TestReconcileInterruptedMemoryGraphReleasesCaptureHolds(t *testing.T) {
	root := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(root, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()

	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	object, err := graph.CreateObject(origin, "capture/object", ttcsnapshot.ObjectKindMetadata, []byte("object"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.SetRoot("branch/root", object); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("capture/object"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(origin, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	// A capture of another origin that shared the object, and did not finish,
	// left its hold. No origin is working.
	held := "remote/9/fork-1/held/" + object.String()
	if err := graph.SetPin(held, object); err != nil {
		t.Fatal(err)
	}

	if err := reconcileInterruptedMemoryGraph(graph, data, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	if graph.HasPin(held) {
		t.Fatal("an interrupted capture's hold on a sealed origin survived reconciliation")
	}
	if got, ok := graph.Root("branch/root"); !ok || got != object {
		t.Fatalf("root = %v, %t; want %v", got, ok, object)
	}
}

// A kernel that accounts swap to cgroups gives a memory cgroup memory.swap.max
// beside memory.max; one that does not gives only memory.max. With neither, as
// on cgroup v1, runsc decides.
func TestCgroupSwapAccounted(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "delegated")
	if err := os.MkdirAll(filepath.Join(parent, "daemon"), 0700); err != nil {
		t.Fatal(err)
	}
	proc := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(proc, []byte("0::/delegated/daemon\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !cgroupSwapAccounted(proc, root) {
		t.Error("a cgroup with no memory interface was judged unaccounted")
	}
	if err := os.WriteFile(filepath.Join(parent, "memory.max"), []byte("max\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if cgroupSwapAccounted(proc, root) {
		t.Error("a memory cgroup without memory.swap.max was judged accounted")
	}
	if err := os.WriteFile(filepath.Join(parent, "memory.swap.max"), []byte("max\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !cgroupSwapAccounted(proc, root) {
		t.Error("a memory cgroup with memory.swap.max was judged unaccounted")
	}
}

// A branch's record keeps its exit code, and its console the raw wait status:
// the two agree however the process ended.
func TestRetainedConsoleExitCodeMatchesItsWaitStatus(t *testing.T) {
	dir := t.TempDir()
	paths := ttcbundle.ConsolePaths{WaitStatus: filepath.Join(dir, "main.wait-status")}
	if err := ttcconsole.WriteWaitStatus(paths.WaitStatus, 7<<8); err != nil {
		t.Fatal(err)
	}
	if err := installRetainedConsoleExitCode(paths, 7); err != nil {
		t.Fatalf("exit code 7 against a status of exit 7: %v", err)
	}
	if err := installRetainedConsoleExitCode(paths, 3); err == nil {
		t.Fatal("exit code 3 was taken for a status of exit 7")
	}
	for code, want := range map[int]uint32{3: 3 << 8, 137: 9, 0: 0} {
		if err := os.Remove(paths.WaitStatus); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := installRetainedConsoleExitCode(paths, code); err != nil {
			t.Fatalf("installing exit code %d: %v", code, err)
		}
		if status, found, err := readConsoleWaitStatus(paths.WaitStatus); err != nil || !found || status != want || waitStatusExitCode(status) != code {
			t.Fatalf("exit code %d installed status %d (found %t, %v), want %d", code, status, found, err, want)
		}
	}
}

// statesBackend is a fakeBackend whose inspection of states alone is
// counted apart from its whole inspection.
type statesBackend struct {
	*fakeBackend
	states int
}

func (b *statesBackend) inspectStates(name string) (InspectInfo, error) {
	b.states++
	return b.fakeBackend.inspect(name)
}

// A command resolves its targets, and a stop its policy, by the states of
// its family's branches alone, where the backend can inspect them alone.
func TestBranchOperationTargetsInspectStatesAlone(t *testing.T) {
	inspected := InspectInfo{}
	inspected.Config.StopSignal = "SIGINT"
	inspected.TTC.Branches = []InspectBranch{
		{Metadata: Branch{ID: "main", State: "running"}},
		{Metadata: Branch{ID: "fork", State: "paused"}},
	}
	backend := &statesBackend{fakeBackend: &fakeBackend{inspectInfo: inspected}}
	targets, info, err := inspectBranchOperationTargets("web", backend, true)
	if err != nil || len(targets) != 2 || info.Config.StopSignal != "SIGINT" {
		t.Fatalf("inspectBranchOperationTargets = (%+v, %+v, %v)", targets, info.Config, err)
	}
	if backend.states != 1 {
		t.Errorf("the states were inspected %d times, want once", backend.states)
	}
	if targets, err := branchOperationTargets("web@fork", backend, false); err != nil || len(targets) != 1 || targets[0].state != "paused" {
		t.Errorf("branchOperationTargets(web@fork) = (%+v, %v)", targets, err)
	}
	if backend.states != 2 {
		t.Errorf("the states were inspected %d times, want twice", backend.states)
	}
}

func TestRuntimeListsBranch(t *testing.T) {
	families := []Family{
		{ID: "other", Branches: []Branch{{ID: "x"}}},
		{ID: "family", Branches: []Branch{{ID: "main"}, {ID: "x"}}},
	}
	if !runtimeListsBranch(families, "family", "x") {
		t.Error("a runtime listing the branch does not run it")
	}
	if runtimeListsBranch(families, "family", "y") || runtimeListsBranch(nil, "family", "x") {
		t.Error("a runtime not listing the branch, or gone, runs it")
	}
	unknown := []Family{{ID: "family", Error: "connection refused", SandboxPID: os.Getpid(), Branches: []Branch{{ID: "main"}}}}
	if !runtimeListsBranch(unknown, "family", "x") {
		t.Error("a live runtime that could not list its branches does not run the branch")
	}
	gone := []Family{{ID: "family", Error: "connection refused", SandboxPID: 0x7fffffff, Branches: []Branch{{ID: "x"}}}}
	if runtimeListsBranch(gone, "family", "x") {
		t.Error("a runtime whose Sentry is gone runs the branch")
	}
}

func TestTriggerBindMountSourcesLooksUpBindSources(t *testing.T) {
	bundle := t.TempDir()
	spec := specs.Spec{Mounts: []specs.Mount{
		{Destination: "/a", Type: "bind", Source: filepath.Join(bundle, "missing-a")},
		{Destination: "/b", Source: filepath.Join(bundle, "missing-b"), Options: []string{"rbind", "ro"}},
		{Destination: "/proc", Type: "proc", Source: "proc"},
	}}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	// Missing sources and other mounts are passed over: runsc reports them.
	triggerBindMountSources(bundle)
	triggerBindMountSources(filepath.Join(bundle, "no-such-bundle"))
	if got := bundleOf([]string{"create", "--bundle", bundle, "id"}); got != bundle {
		t.Fatalf("bundleOf() = %q, want %q", got, bundle)
	}
	if got := bundleOf([]string{"start", "id"}); got != "" {
		t.Fatalf("bundleOf() without a bundle = %q", got)
	}
}

// TestDeleteFinalRuntimeBranchOwnMaking checks that a request deleting the
// runtime that runs alone a branch it is making itself, as a fork rolling back
// does, does not wait for its own mark, which only its return removes and it
// waited for forever, holding its family's lock; and that it waits for
// another request's.
func TestDeleteFinalRuntimeBranchOwnMaking(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$3" = "list" ]; then
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$PPID"
	exit 0
fi
if [ "$3" = "timetravel" ] && [ "$4" = "web" ] && [ "$5" = "branches" ]; then
	echo '[{"ID":"child","State":"running"}]'
	exit 0
fi
if [ "$3" = "delete" ] && [ "$4" = "--force" ] && [ "$5" = "web" ]; then
	touch "$0.deleted"
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, operations: &familyOperations{}}
	target := selector{container: "web", branch: "child"}
	deleted := make(chan error, 1)
	release := func() {
		_, err := b.deleteFinalRuntimeBranch(target)
		deleted <- err
	}
	checkDeleted := func() {
		t.Helper()
		if _, err := os.Stat(runsc + ".deleted"); err != nil {
			t.Fatalf("the runtime was not deleted: %v", err)
		}
		_ = os.Remove(runsc + ".deleted")
	}

	// Another request making the branch keeps the runtime until it is done.
	other := &runtimeBackend{operations: b.operations}
	made := other.beginMaking("web", "child")
	go release()
	select {
	case err := <-deleted:
		t.Fatalf("deleteFinalRuntimeBranch went on during another request's making: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	made()
	if err := <-deleted; err != nil {
		t.Fatalf("deleteFinalRuntimeBranch: %v", err)
	}
	checkDeleted()

	// The request's own making does not.
	done := b.beginMaking("web", "child")
	defer done()
	go release()
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatalf("deleteFinalRuntimeBranch: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deleteFinalRuntimeBranch waited for the request's own making")
	}
	checkDeleted()
}

// TestAttachedTailRelocks checks that an attached command, which gives its
// locks up once its process runs, holds none then, and takes its family's
// back for what it does once the process ends: it did that holding none.
func TestAttachedTailRelocks(t *testing.T) {
	var locked []string
	released := 0
	b := &runtimeBackend{
		dataRoot:          t.TempDir(),
		lifecycleLockHeld: true,
		heldFamilies:      []string{"web"},
		lifecycleReady:    func() { released++ },
		lockFamily: func(id string) func() {
			locked = append(locked, id)
			return func() { locked = append(locked, "-"+id) }
		},
		lockSharedLifecycle: func() func() { return func() {} },
	}
	b.signalLifecycleReady()
	if released != 1 || b.lifecycleLockHeld || b.heldFamilies != nil {
		t.Fatalf("after signalLifecycleReady: released %d times, lifecycleLockHeld %v, heldFamilies %v", released, b.lifecycleLockHeld, b.heldFamilies)
	}
	unlock := b.relockAfterAttach(selector{container: "web", branch: "main"})
	if !slices.Equal(locked, []string{"web"}) || !b.lifecycleLockHeld {
		t.Fatalf("relockAfterAttach took %v, lifecycleLockHeld %v", locked, b.lifecycleLockHeld)
	}
	unlock()
	if !slices.Equal(locked, []string{"web", "-web"}) || b.lifecycleLockHeld {
		t.Fatalf("after the tail: locks %v, lifecycleLockHeld %v", locked, b.lifecycleLockHeld)
	}
	// A command that gave nothing up takes nothing.
	b.relockAfterAttach(selector{container: "web", branch: "main"})()
	if len(locked) != 2 {
		t.Errorf("a second relockAfterAttach took %v", locked[2:])
	}
}

// TestWithBranchStateLeavesTheRecordItCopies checks the record a branch's
// console is set up from once a start beside its peers activates it: the
// branch is active in it, no longer exited as its last incarnation left it,
// and the caller's record is unchanged.
func TestWithBranchStateLeavesTheRecordItCopies(t *testing.T) {
	status := 137
	exitedAt := time.Now().UTC()
	info := ttcbundle.ContainerInfo{ID: "family", Branches: []ttcbundle.BranchInfo{
		{ID: "main", State: "running"},
		{ID: "b1", State: "exited", ExitStatus: &status, ExitedAt: &exitedAt},
	}}
	for _, state := range []string{"running", "paused"} {
		activated := withBranchState(info, "b1", state)
		branch, err := persistentBranchInfo(activated, "b1")
		if err != nil {
			t.Fatal(err)
		}
		if branch.State != state || branch.ExitStatus != nil || branch.ExitedAt != nil {
			t.Errorf("activated %s: branch %+v, want it %s, with no exit", state, branch, state)
		}
		if main, err := persistentBranchInfo(activated, "main"); err != nil || main.State != "running" {
			t.Errorf("activated %s: main %+v, %v, want it unchanged", state, main, err)
		}
	}
	if branch := info.Branches[1]; branch.State != "exited" || branch.ExitStatus == nil || branch.ExitedAt == nil {
		t.Errorf("withBranchState changed the record it copied: %+v", branch)
	}
}

// unrecordedRehydrationFixture is a standalone family, web, whose branch main
// its record has dehydrated, its capture held by the Sentry, which runs f1 as
// well. The fake runsc records a rehydration by creating runsc+".rehydrated"
// and every command in runsc+".log"; with runsc+".full", a rehydration makes
// the family's directory read-only, as a full disk keeps ttcd from recording
// what the Sentry did.
func unrecordedRehydrationFixture(t *testing.T) (runsc, dataRoot string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes whatever the modes say")
	}
	dir := t.TempDir()
	runsc = filepath.Join(dir, "runsc")
	dataRoot = filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	t.Cleanup(func() { _ = os.Chmod(containerDir, 0700) })
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
echo "$3 $5" >> "$0.log"
case "$3" in
list)
	printf '[{"id":"web","pid":%%s,"status":"running"}]\n' "$PPID"
	;;
state)
	printf '{"id":"web","pid":%%s,"status":"running"}\n' "$PPID"
	;;
timetravel)
	case "$5" in
	branches)
		state=dehydrated
		[ -f "$0.rehydrated" ] && state=running
		printf '[{"ID":"main","FilesystemBranch":"main","State":"%%s","InitPID":1},{"ID":"f1","FilesystemBranch":"b-f1","State":"running","InitPID":1}]\n' "$state"
		;;
	unquarantine|page-load-status)
		;;
	rehydrate)
		[ "$6" = "main" ] || exit 2
		touch "$0.rehydrated"
		if [ -f "$0.full" ]; then
			chmod 0500 '%s'
		fi
		;;
	*)
		echo "unexpected timetravel command: $*" >&2
		exit 2
		;;
	esac
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`, containerDir)
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: bundleDir, State: "running", Branches: []ttcbundle.BranchInfo{
			{ID: "main", FilesystemBranch: "main", State: "dehydrated", StorageState: ttcbundle.StorageResident},
			{ID: "f1", FilesystemBranch: "b-f1", State: "running"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return runsc, dataRoot
}

// A rehydration from the capture its Sentry held runs the branch before ttcd
// records it. One that then fails to record it, as on a full disk, has the
// daemon reconcile again, which records the branch as the Sentry runs it.
func TestUnrecordedRehydrationIsReconciled(t *testing.T) {
	runsc, dataRoot := unrecordedRehydrationFixture(t)
	if err := os.WriteFile(runsc+".full", nil, 0600); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	requests := 0
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, operations: &operations, reconcileAgain: func() { requests++ }}
	if err := b.rehydrate(selector{container: "web", branch: "main"}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("a rehydration whose record could not be written: %v, want it refused recording", err)
	}
	if _, err := os.Stat(runsc + ".rehydrated"); err != nil {
		t.Fatalf("the Sentry did not rehydrate main: %v", err)
	}
	if requests != 1 {
		t.Fatalf("an unrecorded rehydration asked for reconciliation %d times, want once", requests)
	}
	recordedState := func() string {
		t.Helper()
		info, err := b.containerStore().LoadContainer("web")
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, "main")
		if err != nil {
			t.Fatal(err)
		}
		return branch.State
	}
	if got := recordedState(); got != "dehydrated" {
		t.Fatalf("main recorded %s, want dehydrated while the disk is full", got)
	}
	// The disk is freed.
	if err := os.Chmod(filepath.Join(dataRoot, "containers", "web"), 0700); err != nil {
		t.Fatal(err)
	}
	if complete, err := b.reconcileRuntimeBranchesWithRecords(); err != nil || !complete {
		t.Fatalf("reconcileRuntimeBranchesWithRecords: complete %v, error %v", complete, err)
	}
	if got := recordedState(); got != "running" {
		t.Fatalf("main recorded %s once reconciled, want running", got)
	}
}

// A cluster node's reconciliation does not record a branch its Sentry
// rehydrated, and a rehydration that failed to record one does not ask for
// it.
func TestUnrecordedClusterRehydrationLeavesReconciliation(t *testing.T) {
	runsc, dataRoot := unrecordedRehydrationFixture(t)
	if err := os.WriteFile(runsc+".full", nil, 0600); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	requests := 0
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, nodeID: "node-a", operations: &operations, reconcileAgain: func() { requests++ }}
	if err := b.rehydrate(selector{container: "web", branch: "main"}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("a rehydration whose record could not be written: %v, want it refused recording", err)
	}
	if _, err := os.Stat(runsc + ".rehydrated"); err != nil {
		t.Fatalf("the Sentry did not rehydrate main: %v", err)
	}
	if requests != 0 {
		t.Fatalf("a cluster node's unrecorded rehydration asked for reconciliation %d times, want none", requests)
	}
}

// A request to reconcile again has the daemon reconcile its roots again
// before its next request that holds the lifecycle lock alone, as once it
// starts.
func TestDaemonReconcilesAgainOnRequest(t *testing.T) {
	runsc, dataRoot := unrecordedRehydrationFixture(t)
	s := &daemonServer{reconciled: make(map[string]uint64)}
	backend := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot}
	s.configureVolumeBackend(backend)
	passes := func() int {
		t.Helper()
		data, err := os.ReadFile(runsc + ".log")
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count("\n"+string(data), "\nlist ")
	}
	s.reconcile(backend)
	if !s.reconciledRoots(backend) {
		t.Fatal("a reconciliation of the roots did not complete")
	}
	listed := passes()
	if listed == 0 {
		t.Fatal("a reconciliation listed no runtimes")
	}
	s.reconcile(backend)
	if got := passes(); got != listed {
		t.Fatalf("reconciled roots were reconciled again: %d listings, want %d", got, listed)
	}
	backend.requestReconciliation()
	if s.reconciledRoots(backend) {
		t.Fatal("roots asked to reconcile again are reconciled")
	}
	// A request that holds the lifecycle lock shared, beside other
	// requests' commands, leaves the pass to one that holds it alone.
	s.reconcile(backend)
	if got := passes(); got != listed {
		t.Fatalf("a request not holding the lifecycle lock alone reconciled again: %d listings, want %d", got, listed)
	}
	if s.reconciledRoots(backend) {
		t.Fatal("roots asked to reconcile again are reconciled without a pass")
	}
	backend.lifecycleAlone = true
	s.reconcile(backend)
	if got := passes(); got <= listed {
		t.Fatal("roots asked to reconcile again were not")
	}
	if !s.reconciledRoots(backend) {
		t.Fatal("a reconciliation asked for did not complete")
	}
}

// A pause or a resume changes the branch in the Sentry before ttcd records
// it. One whose record cannot be written, as on a full disk, is taken back,
// and fails: the record decides. One the runtime does not take back has a
// standalone daemon reconcile again, which pauses or resumes the branch as
// its record does.
func TestUnrecordedPauseOrResumeIsTakenBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes whatever the modes say")
	}
	for _, test := range []struct {
		name, verb, branch, undo, recorded, nodeID string
		stuck                                      bool
		requests                                   int
	}{
		{name: "pause", verb: "pause", branch: "main", undo: "resume", recorded: "running"},
		{name: "resume", verb: "resume", branch: "f1", undo: "pause", recorded: "paused"},
		{name: "pause not taken back", verb: "pause", branch: "main", undo: "resume", recorded: "running", stuck: true, requests: 1},
		{name: "resume not taken back on a cluster node", verb: "resume", branch: "f1", undo: "pause", recorded: "paused", nodeID: "n1", stuck: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			runsc := filepath.Join(dir, "runsc")
			dataRoot := filepath.Join(dir, "data")
			containerDir := filepath.Join(dataRoot, "containers", "web")
			t.Cleanup(func() { _ = os.Chmod(containerDir, 0700) })
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3 $5" in
"list "*)
	printf '[{"id":"web","pid":%%s,"status":"running"}]\n' "$PPID"
	;;
"state "*)
	printf '{"id":"web","pid":%%s,"status":"running"}\n' "$PPID"
	;;
"timetravel branches")
	printf '[{"ID":"main","FilesystemBranch":"main","State":"running","InitPID":1},{"ID":"f1","FilesystemBranch":"b-f1","State":"paused","InitPID":1}]\n'
	;;
"timetravel pause"|"timetravel resume")
	echo "$5 $6" >> "$0.log"
	# The record's disk is full once the Sentry has changed the branch.
	chmod 0500 '%s'
	if [ -f "$0.stuck" ] && [ "$(wc -l < "$0.log")" -gt 1 ]; then
		echo "the branch is stuck" >&2
		exit 1
	fi
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`, containerDir)
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if test.stuck {
				if err := os.WriteFile(runsc+".stuck", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
				ID: "web", Name: "web", BundleDir: bundleDir, State: "running", Branches: []ttcbundle.BranchInfo{
					{ID: "main", FilesystemBranch: "main", State: "running"},
					{ID: "f1", FilesystemBranch: "b-f1", State: "paused"},
				},
			}); err != nil {
				t.Fatal(err)
			}
			var operations familyOperations
			requests := 0
			b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, nodeID: test.nodeID, operations: &operations, reconcileAgain: func() { requests++ }}
			target := selector{container: "web", branch: test.branch}
			var err error
			if test.verb == "pause" {
				err = b.pause(target)
			} else {
				err = b.resume(target)
			}
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("a %s whose record could not be written: %v, want it refused recording", test.verb, err)
			}
			if notTakenBack := strings.Contains(err.Error(), "did not "+test.undo+" "+test.branch+" again"); notTakenBack != test.stuck {
				t.Errorf("a %s the runtime took back reads %q", test.verb, err)
			}
			actions, err := os.ReadFile(runsc + ".log")
			if err != nil {
				t.Fatal(err)
			}
			if got, want := string(actions), test.verb+" "+test.branch+"\n"+test.undo+" "+test.branch+"\n"; got != want {
				t.Errorf("runtime actions %q, want %q", got, want)
			}
			if requests != test.requests {
				t.Errorf("reconciliation asked for %d times, want %d", requests, test.requests)
			}
			info, err := b.containerStore().LoadContainer("web")
			if err != nil {
				t.Fatal(err)
			}
			recorded, err := persistentBranchInfo(info, test.branch)
			if err != nil {
				t.Fatal(err)
			}
			if recorded.State != test.recorded {
				t.Errorf("%s recorded %s, want %s", test.branch, recorded.State, test.recorded)
			}
		})
	}
}

// A stop has the Sentry end its branch before ttcd records the exit, whose
// wait status the branch's console keeps. One whose record cannot be
// written, as on a full disk, has a standalone daemon reconcile again, which
// records the exit from the wait status; a cluster node asks for nothing.
func TestUnrecordedExitAsksForReconciliation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes whatever the modes say")
	}
	for _, nodeID := range []string{"", "n1"} {
		t.Run("node "+nodeID, func(t *testing.T) {
			dataRoot := filepath.Join(t.TempDir(), "data")
			containerDir := filepath.Join(dataRoot, "containers", "web")
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
				Name: "web", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
				Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}, {ID: "f1", ParentID: "main", State: "running"}},
			}); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(containerDir, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(containerDir, 0700) })
			requests := 0
			b := &runtimeBackend{root: "/runtime", runsc: "/runsc", dataRoot: dataRoot, nodeID: nodeID, reconcileAgain: func() { requests++ }}
			b.recordWaitState(selector{container: "web", branch: "f1"}, 0)
			want := 0
			if nodeID == "" {
				want = 1
			}
			if requests != want {
				t.Errorf("an unrecorded exit asked for reconciliation %d times, want %d", requests, want)
			}
			info, err := ttcbundle.Store{Root: dataRoot}.LoadContainer("web")
			if err != nil {
				t.Fatal(err)
			}
			if branch, err := persistentBranchInfo(info, "f1"); err != nil || branch.State != "running" {
				t.Fatalf("f1 recorded %+v, %v; want it running, its exit unrecorded", branch, err)
			}
		})
	}
}

// A removal destroys its branch in the Sentry, and its filesystems, before
// it removes the branch's record. One whose record cannot be written, as on
// a full disk, has a standalone daemon reconcile again, which, once the
// record can be written, finishes the removal: the branch, which ps listed
// as running and exec could not find, is gone.
func TestUnrecordedRemovalIsFinished(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes whatever the modes say")
	}
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	dataRoot := filepath.Join(dir, "data")
	containerDir := filepath.Join(dataRoot, "containers", "web")
	// The Sentry's destroy of child makes the record unwritable, as the disk
	// filling up then would.
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3" in
list)
	printf '[{"id":"web","pid":%%s,"status":"running"}]\n' "$PPID"
	;;
timetravel)
	case "$5" in
	branches)
		if [ -e "$0.destroyed" ]; then
			printf '[{"ID":"main","FilesystemBranch":"main","State":"running"}]\n'
		else
			printf '[{"ID":"main","FilesystemBranch":"main","State":"running"},{"ID":"child","FilesystemBranch":"b-child","State":"running"}]\n'
		fi
		;;
	prepare-stop|filesystem-reclaim|filesystem-gc)
		echo "$5 $6" >> "$0.log"
		;;
	destroy-reclaim)
		echo "$5 $6" >> "$0.log"
		: > "$0.destroyed"
		chmod 0500 %q
		;;
	*)
		echo "unexpected timetravel command: $*" >&2
		exit 2
		;;
	esac
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`, containerDir)
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(containerDir, 0700) })
	upper := filepath.Join(containerDir, "rootfs-upper")
	if err := os.MkdirAll(containerDir, 0700); err != nil {
		t.Fatal(err)
	}
	manager, err := ttcvolume.OpenManager(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := manager.CreatePrivate(upper, "rootfs-upper")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.Fork(ttcvolume.MainBranch, "b-child"); err != nil {
		t.Fatal(err)
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	repositories, err := json.Marshal([]specutils.TTCVolumeRepository{{
		Source: specutils.TTCRootfsUpperSource, Path: upper, Branch: ttcvolume.MainBranch,
		CopyMode: string(ttcvolume.CopyModeFull), Private: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{"annotations": map[string]string{specutils.AnnotationTTCVolumeRepositories: string(repositories)}})
	if err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		Name: "web", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(),
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", FilesystemBranch: "main", State: "running"},
			{ID: "child", ParentID: "main", FilesystemBranch: "b-child", State: "running"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	requests := 0
	b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: dataRoot, reconcileAgain: func() { requests++ }}
	branches := func() []string {
		t.Helper()
		info, err := ttcbundle.Store{Root: dataRoot}.LoadContainer("web")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, branch := range info.Branches {
			ids = append(ids, branch.ID)
		}
		return ids
	}
	if err := b.destroy(selector{container: "web", branch: "child"}, true); err == nil || !strings.Contains(err.Error(), "persisting deletion") {
		t.Fatalf("removing child whose record cannot be written: %v, want it to fail persisting the deletion", err)
	}
	if requests != 1 {
		t.Errorf("an unrecorded removal asked for reconciliation %d times, want 1", requests)
	}
	if got := branches(); !slices.Equal(got, []string{"main", "child"}) {
		t.Fatalf("branches after the unrecorded removal: %v, want main and child", got)
	}
	if err := os.Chmod(containerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := b.reconcileRuntimeBranchesWithRecords(); err != nil {
		t.Fatalf("reconcileRuntimeBranchesWithRecords: %v", err)
	}
	if got := branches(); !slices.Equal(got, []string{"main"}) {
		t.Errorf("branches once reconciled: %v, want main", got)
	}
}

// A launch records the start of its branch before the request gives its lock
// up: a detached run's, as it did, and a standalone daemon's attached run's,
// which exec and every other command refused as created, or as exited, for as
// long as it ran. A cluster node records an attached run's start once its
// client detaches (see TestRecordLaunchState). A start whose record cannot be
// written, as on a full disk, is taken back: its runtime is deleted, and its
// record is as it was.
func TestLaunchRecordsItsStart(t *testing.T) {
	target := selector{container: "demo", branch: defaultBranchID}
	stateOf := func(t *testing.T, b *runtimeBackend) ttcbundle.BranchInfo {
		t.Helper()
		info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, defaultBranchID)
		if err != nil {
			t.Fatal(err)
		}
		return branch
	}
	for _, test := range []struct {
		name   string
		nodeID string
		detach bool
		want   string
	}{
		{"standalone attached", "", false, "running"},
		{"standalone detached", "", true, "running"},
		{"cluster attached", "n1", false, "exited"},
		{"cluster detached", "n1", true, "running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b, _ := failedStartFixture(t, "", nil)
			b.nodeID = test.nodeID
			info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
			if err != nil {
				t.Fatal(err)
			}
			if err := b.recordLaunchedStart(info, target, test.detach); err != nil {
				t.Fatal(err)
			}
			branch := stateOf(t, b)
			if branch.State != test.want {
				t.Errorf("recorded %q, want %q", branch.State, test.want)
			}
			if test.want == "running" && branch.NodeID != test.nodeID {
				t.Errorf("recorded node %q, want %q", branch.NodeID, test.nodeID)
			}
		})
	}
	t.Run("unrecorded", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads and writes whatever the modes say")
		}
		b, _ := failedStartFixture(t, "", nil)
		if err := os.WriteFile(b.runsc, []byte("#!/bin/sh\necho \"$*\" >> \"$0.log\"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
		if err != nil {
			t.Fatal(err)
		}
		containerDir := filepath.Join(b.dataRoot, "containers", "demo")
		if err := os.Chmod(containerDir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(containerDir, 0700) })
		if err := b.recordLaunchedStart(info, target, true); err == nil || !strings.Contains(err.Error(), "recording the start of demo@main") {
			t.Errorf("a start whose record cannot be written: %v, want it to fail recording the start", err)
		}
		if err := os.Chmod(containerDir, 0700); err != nil {
			t.Fatal(err)
		}
		log, err := os.ReadFile(b.runsc + ".log")
		if err != nil || !strings.Contains(string(log), "delete --force demo") {
			t.Errorf("runtime commands %q, %v; want the runtime deleted", log, err)
		}
		if branch := stateOf(t, b); branch.State != "exited" {
			t.Errorf("recorded %q, want the branch exited still", branch.State)
		}
	})
}

// recordLaunchState records an attached run's exit, and on a cluster node the
// start of an attached run whose client detached from it; every other start
// launch recorded, and it does not record it again. An exit whose record
// cannot be written has a standalone daemon reconcile again, which records it
// from the branch's wait status; a cluster node asks for nothing.
func TestRecordLaunchState(t *testing.T) {
	target := selector{container: "demo", branch: defaultBranchID}
	stateOf := func(t *testing.T, b *runtimeBackend) ttcbundle.BranchInfo {
		t.Helper()
		info, err := ttcbundle.Store{Root: b.dataRoot}.LoadContainer("demo")
		if err != nil {
			t.Fatal(err)
		}
		branch, err := persistentBranchInfo(info, defaultBranchID)
		if err != nil {
			t.Fatal(err)
		}
		return branch
	}
	for _, test := range []struct {
		name             string
		nodeID           string
		launchedDetached bool
		want             string
	}{
		{"standalone attached", "", false, "exited"},
		{"standalone detached", "", true, "exited"},
		{"cluster attached", "n1", false, "running"},
		{"cluster detached", "n1", true, "exited"},
	} {
		t.Run("running "+test.name, func(t *testing.T) {
			// The fixture's record has the branch exited: a start recorded
			// here runs it.
			b, _ := failedStartFixture(t, "", nil)
			b.nodeID = test.nodeID
			b.recordLaunchState(target, test.launchedDetached, true, 0)
			if branch := stateOf(t, b); branch.State != test.want {
				t.Errorf("recorded %q, want %q", branch.State, test.want)
			}
		})
	}
	running := func(info *ttcbundle.ContainerInfo) {
		info.State, info.ExitStatus = "running", nil
		info.Branches[0].State, info.Branches[0].ExitStatus = "running", nil
	}
	for _, nodeID := range []string{"", "n1"} {
		t.Run("exit on node "+nodeID, func(t *testing.T) {
			b, _ := failedStartFixture(t, "", running)
			b.nodeID = nodeID
			requests := 0
			b.reconcileAgain = func() { requests++ }
			b.recordLaunchState(target, false, false, 7)
			if branch := stateOf(t, b); branch.State != "exited" || branch.ExitStatus == nil || *branch.ExitStatus != 7 {
				t.Errorf("recorded %q with status %v, want exited with 7", branch.State, branch.ExitStatus)
			}
			if requests != 0 {
				t.Errorf("a recorded exit asked for reconciliation %d times", requests)
			}
			if os.Geteuid() == 0 {
				t.Skip("root reads and writes whatever the modes say")
			}
			b, _ = failedStartFixture(t, "", running)
			b.nodeID = nodeID
			b.reconcileAgain = func() { requests++ }
			containerDir := filepath.Join(b.dataRoot, "containers", "demo")
			if err := os.Chmod(containerDir, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(containerDir, 0700) })
			b.recordLaunchState(target, false, false, 7)
			want := 0
			if nodeID == "" {
				want = 1
			}
			if requests != want {
				t.Errorf("an unrecorded exit asked for reconciliation %d times, want %d", requests, want)
			}
			if err := os.Chmod(containerDir, 0700); err != nil {
				t.Fatal(err)
			}
			if branch := stateOf(t, b); branch.State != "running" {
				t.Errorf("recorded %q, want running, its exit unrecorded", branch.State)
			}
		})
	}
}
