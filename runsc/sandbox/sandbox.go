// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sandbox creates and manipulates sandboxes.
package sandbox

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/sys/capability"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/cleanup"
	"gvisor.dev/gvisor/pkg/control/api"
	"gvisor.dev/gvisor/pkg/control/client"
	"gvisor.dev/gvisor/pkg/control/server"
	"gvisor.dev/gvisor/pkg/coverage"
	"gvisor.dev/gvisor/pkg/fd"
	"gvisor.dev/gvisor/pkg/hostos"
	"gvisor.dev/gvisor/pkg/log"
	metricpb "gvisor.dev/gvisor/pkg/metric/metric_go_proto"
	"gvisor.dev/gvisor/pkg/pinring"
	"gvisor.dev/gvisor/pkg/prometheus"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/sentry/devices/nvproxy/nvconf"
	"gvisor.dev/gvisor/pkg/sentry/fscheckpoint"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform/platformdesc"
	"gvisor.dev/gvisor/pkg/sentry/seccheck"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/boot/procfs"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/cgroup"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/console"
	"gvisor.dev/gvisor/runsc/donation"
	"gvisor.dev/gvisor/runsc/gvisorbinaries"
	"gvisor.dev/gvisor/runsc/hostsettings"
	"gvisor.dev/gvisor/runsc/profile"
	"gvisor.dev/gvisor/runsc/specutils"
	"gvisor.dev/gvisor/runsc/starttime"
)

const (
	// namespaceAnnotation is a pod annotation populated by containerd.
	// It contains the name of the pod that a sandbox is in when running in Kubernetes.
	podNameAnnotation = "io.kubernetes.cri.sandbox-name"

	// namespaceAnnotation is a pod annotation populated by containerd.
	// It contains the namespace of the pod that a sandbox is in when running in Kubernetes.
	namespaceAnnotation = "io.kubernetes.cri.sandbox-namespace"

	// checkpointGCSOptsFileName is a file that may exist in an image-path
	// directory that specifies options for storing checkpoint files in GCS.
	checkpointGCSOptsFileName = "gcs_opts.json"
)

func controlSocketName(id string) string {
	return fmt.Sprintf("runsc-%s.sock", id)
}

// ttcRunDirEnv names the directory in which ttcd, which sets it for the runsc
// it runs, keeps the Unix sockets of its sandboxes.
const ttcRunDirEnv = "TTC_RUN_DIR"

// TTCRunDir returns the directory in which the ttcd that runs this runsc keeps
// the Unix sockets of its sandboxes, or "" if no ttcd runs it. A socket there
// needs a name of at most 22 bytes to fit any root the ttcd accepts.
func TTCRunDir() string {
	return os.Getenv(ttcRunDirEnv)
}

// ttcControlSocketName is the name of a sandbox's control socket in ttcd's run
// directory: that ttcd gives the socket of its root's key, rootDir and id.
func ttcControlSocketName(rootDir, id string) string {
	digest := sha256.Sum256([]byte(filepath.Clean(rootDir) + "\x00" + id))
	return fmt.Sprintf("c%x.sock", digest[:8])
}

// fallbackControlSocketName keeps fallback paths short and namespaces them by
// runsc root. Two ttcd instances on one host may intentionally manage the same
// logical container ID in different node-local roots during a remote fork or
// migration; the historical ID-only /tmp name made those sandboxes collide.
func fallbackControlSocketName(rootDir, id string) string {
	digest := sha256.Sum256([]byte(filepath.Clean(rootDir) + "\x00" + id))
	return fmt.Sprintf("runsc-%x.sock", digest[:16])
}

// createControlSocket finds a location and creates the socket used to
// communicate with the sandbox. The socket is a UDS on the host filesystem.
//
// Note that abstract sockets are *not* used, because any user can connect to
// them. There is no file mode protecting abstract sockets.
func createControlSocket(rootDir, id string) (string, int, error) {
	name := controlSocketName(id)
	fallbackName := fallbackControlSocketName(rootDir, id)

	// Only use absolute paths to guarantee resolution from anywhere.
	locations := []struct {
		dir  string
		name string
	}{
		{dir: rootDir, name: name},
		{dir: "/var/run", name: fallbackName},
		{dir: "/run", name: fallbackName},
		{dir: "/tmp", name: fallbackName},
	}
	if dir := TTCRunDir(); dir != "" {
		// ttcd keeps every socket of its sandboxes in the run directory of
		// its root, under a name short enough for any root it accepts.
		locations = locations[:1]
		locations[0].dir, locations[0].name = dir, ttcControlSocketName(rootDir, id)
	}
	for _, location := range locations {
		path := filepath.Join(location.dir, location.name)
		log.Debugf("Attempting to create socket file %q", path)
		fd, err := server.CreateSocket(path)
		if err == nil {
			log.Debugf("Using socket file %q", path)
			return path, fd, nil
		}
		log.Debugf("Failed to create socket file %q: %v", path, err)
	}
	return "", -1, fmt.Errorf("unable to find location to write socket file")
}

// Pid is an atomic type that implements JSON marshal/unmarshal interfaces.
type Pid struct {
	val atomicbitops.Int64
}

// Store stores the PID in p.
func (p *Pid) Store(pid int) {
	p.val.Store(int64(pid))
}

// Load loads the PID from p.
func (p *Pid) Load() int {
	return int(p.val.Load())
}

// UnmarshalJSON implements json.Unmarshaler.UnmarshalJSON.
func (p *Pid) UnmarshalJSON(b []byte) error {
	var pid int

	if err := json.Unmarshal(b, &pid); err != nil {
		return err
	}
	p.Store(pid)
	return nil
}

// MarshalJSON implements json.Marshaler.MarshalJSON
func (p *Pid) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.Load())
}

// Sandbox wraps a sandbox process.
//
// It is used to start/stop sandbox process (and associated processes like
// gofers), as well as for running and manipulating containers inside a running
// sandbox.
//
// A copy is saved for each container; configuration changes are not
// synchronized across copies. Mutable caches such as restore-time savings
// are synchronized within each instance. Saving or loading an instance
// requires exclusive access to its serialized fields.
type Sandbox struct {
	// ID is the id of the sandbox (immutable). By convention, this is the same
	// ID as the first container run in the sandbox.
	ID string `json:"id"`

	// PodName is the name of the Kubernetes Pod (if any) that this sandbox
	// represents. Unset if not running under containerd or Kubernetes.
	PodName string `json:"podName"`

	// Namespace is the Kubernetes namespace (if any) of the pod that this
	// sandbox represents. Unset if not running under containerd or Kubernetes.
	Namespace string `json:"namespace"`

	// Pid is the pid of the running sandbox. May be 0 if the sandbox
	// is not running.
	Pid Pid `json:"pid"`

	// PidIdentity is the specutils.ProcessIdentity of the sandbox process,
	// which distinguishes it from processes that later reuse its PID.
	// Zero if unknown.
	PidIdentity uint64 `json:"pidIdentity,omitempty"`

	// UID is the user ID in the parent namespace that the sandbox is running as.
	UID int `json:"uid"`
	// GID is the group ID in the parent namespace that the sandbox is running as.
	GID int `json:"gid"`

	// CgroupJSON contains the cgroup configuration that the sandbox is part of
	// and allow serialization of the configuration into json
	CgroupJSON cgroup.CgroupJSON `json:"cgroup"`

	// CPULimits, if set, are the CPU limits of the cgroup in CgroupJSON.
	CPULimits *CPULimits `json:"cpuLimits,omitempty"`

	// In a sandbox with no root container and with CPULimits set,
	// `Creating` is set to true from sandbox creation until its first
	// subcontainer starts. During this time, the sandbox keeps its
	// creation-time CPU limit. Cleared by `Sandbox.MarkCreated`.
	Creating bool `json:"creating,omitempty"`

	// OriginalOOMScoreAdj stores the value of oom_score_adj when the sandbox
	// started, before it may be modified.
	OriginalOOMScoreAdj int `json:"originalOomScoreAdj"`

	// RegisteredMetrics is the set of metrics registered in the sandbox before
	// it starts running untrusted code, so that a compromised sandbox cannot
	// produce bogus metrics.
	// Set when the root container starts/is restored,
	// if the sandbox is configured to export metrics at all.
	RegisteredMetrics *metricpb.MetricRegistration `json:"registeredMetrics"`

	// MetricMetadata are key-value pairs that are useful to export about this
	// sandbox, but not part of the set of labels that uniquely identify it.
	// They are static once initialized, and typically contain high-level
	// configuration information about the sandbox.
	MetricMetadata map[string]string `json:"metricMetadata"`

	// MetricServerAddress is the address of the metric server that this sandbox
	// intends to export metrics for.
	// Only populated if exporting metrics was requested when the sandbox was
	// created.
	MetricServerAddress string `json:"metricServerAddress"`

	// ControlSocketPath is the path to the sandbox's uRPC server socket.
	// Connections to the sandbox are made through this.
	// DO NOT access this directly, use getControlSocketPath() instead.
	ControlSocketPath string `json:"controlSocketPath"`

	// MountHints provides extra information about container mounts that apply
	// to the entire pod.
	MountHints *sentryapi.PodMountHints `json:"mountHints"`

	// FSRestore indicates whether filesystem restore files were donated to the
	// sandbox during creation.
	FSRestore bool `json:"fsRestore"`

	// StartTime is the time the sandbox was started.
	StartTime time.Time `json:"startTime"`

	// NoRootContainer records how the sandbox was booted. See
	// Args.NoRootContainer.
	NoRootContainer bool `json:"noRootContainer"`

	// rootDir is the same as config.Config.RootDir. It represents the runtime
	// root directory being used by the current runsc invocation. It's not saved
	// to json, because the RootDir can change across runsc invocations.
	// Depending on the caller's mount namespace, the path can vary.
	rootDir string `nojson:"true"`

	// child is set if a sandbox process is a child of the current process.
	//
	// This field isn't saved to json, because only a creator of sandbox
	// will have it as a child process.
	child bool `nojson:"true"`

	// statusMu protects status.
	statusMu sync.Mutex `nojson:"true"`

	// status is the exit status of a sandbox process. It's only set if the
	// child==true and the sandbox was waited on. This field allows for multiple
	// threads to wait on sandbox and get the exit code, since Linux will return
	// WaitStatus to one of the waiters only.
	status unix.WaitStatus `nojson:"true"`

	// Checkpointed will be true when the sandbox has been checkpointed.
	Checkpointed bool `json:"checkpointed"`

	// Restored will be true when the sandbox has been restored.
	Restored bool `json:"restored"`

	// savingsMu protects the cached time saved by restoration.
	savingsMu sync.Mutex `nojson:"true"`

	// CPUTimeSaved contains the CPU time saved when the sandbox has been restored.
	//
	// +checklocks:savingsMu
	CPUTimeSaved time.Duration `json:"cpuTimeSaved"`

	// WallTimeSaved contains the wall time saved when the sandbox has been restored.
	//
	// +checklocks:savingsMu
	WallTimeSaved time.Duration `json:"wallTimeSaved"`
}

// Getpid returns the process ID of the sandbox process.
func (s *Sandbox) Getpid() int {
	return s.Pid.Load()
}

// Args is used to configure a new sandbox.
type Args struct {
	// ID is the sandbox unique identifier.
	ID string

	// Spec is the OCI spec that describes the container.
	Spec *specs.Spec

	// BundleDir is the directory containing the container bundle.
	BundleDir string

	// ConsoleSocket is the path to a unix domain socket that will receive
	// the console FD. It may be empty.
	ConsoleSocket string

	// UserLog is the filename to send user-visible logs to. It may be empty.
	UserLog string

	// IOFiles is the list of image files and/or socket files that connect to
	// a gofer endpoint for the mount points using Gofers. They must be in the
	// same order as mounts appear in the spec.
	IOFiles []*os.File

	// File that connects to a gofer endpoint for a device mount point at /dev.
	DevIOFile *os.File

	// GoferFilestoreFiles are the regular files that will back the overlayfs or
	// tmpfs mount if a gofer mount is to be overlaid.
	GoferFilestoreFiles []*os.File

	// GoferMountConfs contains information about how the gofer mounts have been
	// configured. The first entry is for rootfs and the following entries are
	// for bind mounts in Spec.Mounts (in the same order).
	GoferMountConfs specutils.GoferMountConfFlags

	// MountHints provides extra information about containers mounts that apply
	// to the entire pod.
	MountHints *sentryapi.PodMountHints

	// SpecFile is a specutils.CopySpec copy of Spec. Caller closes it.
	SpecFile *os.File

	// MountsFile is a file container mount information from the spec. It's
	// equivalent to the mounts from the spec, except that all paths have been
	// resolved to their final absolute location.
	MountsFile *os.File

	// Gcgroup is the cgroup that the sandbox is part of.
	Cgroup cgroup.Cgroup

	// CPULimits, if set, are the CPU limits of `Cgroup`, which currently has
	// the lifecycle limit.
	CPULimits *CPULimits

	// CloneIntoCgroupFD, when non-nil, is an FD to `Cgroup`'s directory. The
	// sandbox process is created inside the cgroup via `CLONE_INTO_CGROUP`.
	CloneIntoCgroupFD *os.File

	// Attached indicates that the sandbox lifecycle is attached with the caller.
	// If the caller exits, the sandbox should exit too.
	Attached bool

	// SinkFiles is the an ordered array of files to be used by seccheck sinks
	// configured from the --pod-init-config file.
	SinkFiles []*os.File

	// PassFiles are user-supplied files from the host to be exposed to the
	// sandboxed app.
	PassFiles map[int]*os.File

	// ExecFile is the file from the host used for program execution.
	ExecFile *os.File

	// If FSRestoreImagePaths is non-empty, it lists paths to filesystem
	// checkpoints that should be restored. Combining bundles from different
	// checkpoints is only supported on fresh container creation (create/run);
	// during sentry state restore, all bundles must come from the same
	// checkpoint as the sentry state image. If FSRestoreDirect is true,
	// open filesystem checkpoint files using O_DIRECT.
	FSRestoreImagePaths []string
	FSRestoreDirect     bool

	// NoRootContainer boots without a root container: no gofer FDs, no root
	// process. See container.Args.NoRootContainer.
	NoRootContainer bool
}

// New creates the sandbox process. The caller must call Destroy() on the
// sandbox.
func New(conf *config.Config, args *Args) (*Sandbox, error) {
	s := &Sandbox{
		ID: args.ID,
		CgroupJSON: cgroup.CgroupJSON{
			Cgroup: args.Cgroup,
		},
		CPULimits:           args.CPULimits,
		UID:                 -1, // prevent usage before it's set.
		GID:                 -1, // prevent usage before it's set.
		MetricMetadata:      conf.MetricMetadata(),
		MetricServerAddress: conf.MetricServer,
		MountHints:          args.MountHints,
		StartTime:           starttime.Get(),
		NoRootContainer:     args.NoRootContainer,
		Creating:            args.NoRootContainer && args.CPULimits != nil,
	}
	if args.Spec != nil && args.Spec.Annotations != nil {
		s.PodName = args.Spec.Annotations[podNameAnnotation]
		s.Namespace = args.Spec.Annotations[namespaceAnnotation]
	}

	// The Cleanup object cleans up partially created sandboxes when an error
	// occurs. Any errors occurring during cleanup itself are ignored.
	c := cleanup.Make(func() {
		if err := s.destroy(); err != nil {
			log.Warningf("error destroying sandbox: %v", err)
		}
	})
	defer c.Clean()

	if len(conf.PodInitConfig) > 0 {
		initConf, err := sentryapi.LoadInitConfig(conf.PodInitConfig)
		if err != nil {
			return nil, fmt.Errorf("loading init config file: %w", err)
		}
		args.SinkFiles, err = initConf.Setup()
		if err != nil {
			return nil, fmt.Errorf("cannot init config: %w", err)
		}
	}

	if err := s.createSandboxProcess(conf, args); err != nil {
		return nil, fmt.Errorf("cannot create sandbox process: %w", err)
	}

	c.Release()
	return s, nil
}

// CreateSubcontainer creates a container inside the sandbox.
func (s *Sandbox) CreateSubcontainer(conf *config.Config, cid string, tty *os.File) error {
	log.Debugf("Create sub-container %q in sandbox %q, PID: %d", cid, s.ID, s.Pid.Load())

	var files []*os.File
	if tty != nil {
		files = []*os.File{tty}
	}
	if err := s.configureStdios(conf, files); err != nil {
		return err
	}

	args := sentryapi.CreateArgs{
		CID:         cid,
		FilePayload: urpc.FilePayload{Files: files},
	}
	if err := s.call(sentryapi.ContMgrCreateSubcontainer, &args, nil); err != nil {
		return fmt.Errorf("creating sub-container %q: %w", cid, err)
	}
	return nil
}

func getDisableIPv6(spec *specs.Spec) (bool, error) {
	if spec.Linux == nil || spec.Linux.Sysctl == nil {
		return false, nil
	}
	val, ok := spec.Linux.Sysctl["net.ipv6.conf.all.disable_ipv6"]
	if !ok {
		return false, nil
	}
	valInt, err := strconv.Atoi(val)
	if err != nil {
		return false, fmt.Errorf("getting net.ipv6.conf.all.disable_ipv6=%s: %w", val, err)
	}
	return valInt != 0, nil
}

// StartRoot starts running the root container process inside the sandbox.
func (s *Sandbox) StartRoot(conf *config.Config, spec *specs.Spec) error {
	waitRegisteredMetrics := s.fetchRegisteredMetrics()
	if err := hostsettings.Handle(conf); err != nil {
		return fmt.Errorf("host settings: %w (use --host-settings=ignore to bypass)", err)
	}
	pid := s.Pid.Load()
	log.Debugf("Start root sandbox %q, PID: %d", s.ID, pid)
	conn, err := s.sandboxConnect()
	if err != nil {
		return err
	}
	defer conn.Close()

	var disableIPv6 bool
	disableIPv6, err = getDisableIPv6(spec)
	if err != nil {
		return err
	}
	// Configure the network.
	if err := setupNetwork(conn, pid, conf, disableIPv6, false); err != nil {
		return fmt.Errorf("setting up network: %w", err)
	}

	registeredMetrics, err := waitRegisteredMetrics()
	if err != nil {
		return err
	}

	// Send a message to the sandbox control server to start the root container.
	if err := conn.Call(sentryapi.ContMgrRootContainerStart, &s.ID, nil); err != nil {
		return fmt.Errorf("starting root container: %w", err)
	}
	s.RegisteredMetrics = registeredMetrics
	if s.Creating {
		log.Infof("[Lifecycle CPU] Keeping the creation CPU limit until the first container of sandbox %q starts", s.ID)
		return nil
	}
	return s.applyAppCPULimit(cpuPhaseCreation)
}

// StartSubcontainer starts running a sub-container inside the sandbox.
func (s *Sandbox) StartSubcontainer(spec *specs.Spec, conf *config.Config, cid string, stdios, goferFiles, goferFilestores []*os.File, devIOFile *os.File, goferConfs []specutils.GoferMountConf) error {
	log.Debugf("Start sub-container %q in sandbox %q, PID: %d", cid, s.ID, s.Pid.Load())

	if err := s.configureStdios(conf, stdios); err != nil {
		return err
	}
	s.fixPidns(spec)

	var rootfsUpperTarFile *os.File
	if path := specutils.RootfsTarUpperPath(spec); path != "" {
		var err error
		rootfsUpperTarFile, err = os.OpenFile(path, rootfsUpperTarFlags(path), 0644)
		if err != nil {
			return fmt.Errorf("opening rootfs upper tar file: %v", err)
		}
	}
	if rootfsUpperTarFile != nil {
		defer rootfsUpperTarFile.Close()
	}

	// The payload contains (in this specific order):
	// * stdin/stdout/stderr (optional: only present when not using TTY)
	// * The subcontainer's gofer filestore files (optional)
	// * The subcontainer's dev gofer file (optional)
	// * The TAR file that contains the upper layer changes of the overlay rootfs.
	// * Gofer files.
	payload := urpc.FilePayload{}
	payload.Files = append(payload.Files, stdios...)
	payload.Files = append(payload.Files, goferFilestores...)
	if devIOFile != nil {
		payload.Files = append(payload.Files, devIOFile)
	}
	if rootfsUpperTarFile != nil {
		payload.Files = append(payload.Files, rootfsUpperTarFile)
	}
	payload.Files = append(payload.Files, goferFiles...)

	// Start running the container.
	args := sentryapi.StartArgs{
		Spec:                        spec,
		Conf:                        conf,
		CID:                         cid,
		NumGoferFilestoreFDs:        len(goferFilestores),
		IsDevIoFilePresent:          devIOFile != nil,
		GoferMountConfs:             goferConfs,
		IsRootfsUpperTarFilePresent: rootfsUpperTarFile != nil,
		FilePayload:                 payload,
	}
	if err := s.call(sentryapi.ContMgrStartSubcontainer, &args, nil); err != nil {
		return fmt.Errorf("starting sub-container %v: %w", spec.Process.Args, err)
	}
	return nil
}

// DirectIO controls whether the checkpoint pages file is read with O_DIRECT.
// This bypasses the host page cache, which is faster and saves memory when the
// checkpoint is not already cached and will not be read again on this host.
type DirectIO int

// DirectIO values.
const (
	// DirectIOAuto uses O_DIRECT for GPU restores if the filesystem holding
	// the pages file supports it. GPU checkpoints are large and typically
	// restored once per host.
	DirectIOAuto DirectIO = iota

	// DirectIOOn always uses O_DIRECT. Restore fails if the filesystem holding
	// the pages file does not support it.
	DirectIOOn

	// DirectIOOff never uses O_DIRECT.
	DirectIOOff
)

// Set implements flag.Value.
func (d *DirectIO) Set(v string) error {
	switch v {
	case "auto":
		*d = DirectIOAuto
	case "on":
		*d = DirectIOOn
	case "off":
		*d = DirectIOOff
	default:
		return fmt.Errorf("invalid direct I/O mode %q", v)
	}
	return nil
}

// Get implements flag.Value.
func (d DirectIO) Get() any {
	return d
}

// String implements flag.Value.
func (d DirectIO) String() string {
	switch d {
	case DirectIOAuto:
		return "auto"
	case DirectIOOn:
		return "on"
	case DirectIOOff:
		return "off"
	}
	panic(fmt.Sprintf("invalid direct I/O mode %d", d))
}

// Restore sends the restore call for a container in the sandbox.
func (s *Sandbox) Restore(conf *config.Config, spec *specs.Spec, cid string, imagePath string, directIO DirectIO, background bool, networkArgs *sentryapi.CreateLinksAndRoutesArgs) error {
	waitRegisteredMetrics := s.fetchRegisteredMetrics()
	if err := hostsettings.Handle(conf); err != nil {
		return fmt.Errorf("host settings: %w (use --host-settings=ignore to bypass)", err)
	}

	log.Debugf("Restore sandbox %q from path %q", s.ID, imagePath)

	s.Creating = false
	// TODO(fvoznika): Once `runsc create --for-restore` exists, this should
	// become a no-op and no longer be needed:
	if err := s.switchCPULimit(cpuPhaseCreation, cpuPhaseLifecycle); err != nil {
		log.Warningf("[Lifecycle CPU] Restore will run under the creation CPU limit: %v. This affects gVisor restore speed.", err)
	}

	if !s.FSRestore && HasFSCheckpointManifest(imagePath) {
		return fmt.Errorf("cannot restore split filesystem checkpoint: sandbox was created without filesystem restore support")
	}

	opt := sentryapi.RestoreOpts{
		Background:     background,
		SplitFSRestore: s.FSRestore,
	}
	defer func() {
		for _, f := range opt.FilePayload.Files {
			_ = f.Close()
		}
	}()
	if directIO == DirectIOAuto && !specutils.NVProxyEnabled(spec, conf) {
		directIO = DirectIOOff
	}
	if err := s.setRestoreOpts(conf, imagePath, directIO, &opt); err != nil {
		return err
	}

	// If the platform needs a device FD we must pass it in.
	if deviceFile, err := deviceFileForPlatform(conf.Platform, conf.PlatformDeviceFor(conf.Platform)); err != nil {
		return err
	} else if deviceFile != nil {
		defer deviceFile.Close()
		opt.HaveDeviceFile = true
		opt.FilePayload.Files = append(opt.FilePayload.Files, deviceFile.ReleaseToFile("device file"))
	}

	conn, err := s.sandboxConnect()
	if err != nil {
		return err
	}
	defer conn.Close()

	if networkArgs == nil {
		var disableIPv6 bool
		disableIPv6, err = getDisableIPv6(spec)
		if err != nil {
			return err
		}
		// Scrape the host network to get the network config and store it in the
		// loader. The kernel will restore loaded network stack with this config.
		if err := setupNetwork(conn, s.Pid.Load(), conf, disableIPv6, true); err != nil {
			return fmt.Errorf("setting up network: %w", err)
		}
	} else {
		// When network args is not nil, set it in the loader which will be used
		// during restore to configure the loaded stack.
		log.Debugf("Setting up network args, config: %+v", networkArgs)
		if err := conn.Call(sentryapi.ContMgrSetNetworkArgs, networkArgs, nil); err != nil {
			return fmt.Errorf("setting network args: %w", err)
		}
	}

	registeredMetrics, err := waitRegisteredMetrics()
	if err != nil {
		return err
	}

	// Restore the container and start the root container.
	var reply sentryapi.RestoreReply
	if err := conn.Call(sentryapi.ContMgrRestore, &opt, &reply); err != nil {
		if opt.UseCheckpointGofer {
			if target := getGCSURIFromImagePath(imagePath); target != "" {
				return fmt.Errorf("restoring container %q from %s: %w", cid, target, err)
			}
		}
		return fmt.Errorf("restoring container %q: %w", cid, err)
	}
	s.RegisteredMetrics = registeredMetrics
	s.Restored = true
	if !reply.KernelStarted {
		return nil
	}
	return s.applyAppCPULimit(cpuPhaseLifecycle)
}

func (s *Sandbox) setRestoreOpts(conf *config.Config, imagePath string, directIO DirectIO, opt *sentryapi.RestoreOpts) error {
	clientSockFile, err := s.maybeStartCheckpointGoferAndGetSocket(conf, s.CgroupJSON.Cgroup, imagePath, "-allow-checkpoint-reads")
	if err != nil {
		return err
	}
	if clientSockFile == nil {
		return s.setRestoreOptsForLocalCheckpointFiles(conf, imagePath, directIO, opt)
	}
	log.Infof("Restoring from GCS via checkpoint gofer")
	opt.FilePayload.Files = append(opt.FilePayload.Files, clientSockFile)
	opt.UseCheckpointGofer = true
	return nil
}

// openPagesFile opens the checkpoint pages file for reading. Its contents are
// page-aligned, so it can be opened with O_DIRECT.
func openPagesFile(dirFD int, imagePath string, directIO DirectIO) (*os.File, error) {
	if directIO != DirectIOOff {
		pf, err := openCheckpointFile(dirFD, imagePath, checkpointfiles.PagesFileName, unix.O_RDONLY|directIOFlag())
		if err == nil || directIO == DirectIOOn || !errors.Is(err, unix.EINVAL) {
			return pf, err
		}
		// EINVAL means that the filesystem does not support O_DIRECT.
		log.Infof("Reading pages file %q through the page cache: O_DIRECT is not supported", path.Join(imagePath, checkpointfiles.PagesFileName))
	}
	return openCheckpointFile(dirFD, imagePath, checkpointfiles.PagesFileName, unix.O_RDONLY)
}

func (s *Sandbox) setRestoreOptsForLocalCheckpointFiles(conf *config.Config, imagePath string, directIO DirectIO, opt *sentryapi.RestoreOpts) error {
	dirFD, err := openRestoreDir(imagePath)
	if err != nil {
		return fmt.Errorf("opening checkpoint directory %q failed: %w", imagePath, err)
	}
	defer unix.Close(dirFD)

	sf, err := openCheckpointFile(dirFD, imagePath, checkpointfiles.StateFileName, unix.O_RDONLY)
	if err != nil {
		return fmt.Errorf("opening state file %q failed: %w", path.Join(imagePath, checkpointfiles.StateFileName), err)
	}
	opt.FilePayload.Files = append(opt.FilePayload.Files, sf)

	// If either the pages metadata file or pages file exist, both must exist,
	// and we must pass them in.
	if pmf, err := openCheckpointFile(dirFD, imagePath, checkpointfiles.PagesMetadataFileName, unix.O_RDONLY); err == nil {
		opt.FilePayload.Files = append(opt.FilePayload.Files, pmf)
		pf, err := openPagesFile(dirFD, imagePath, directIO)
		if err != nil {
			return fmt.Errorf("opening pages file %q failed: %w", path.Join(imagePath, checkpointfiles.PagesFileName), err)
		}
		opt.FilePayload.Files = append(opt.FilePayload.Files, pf)
		opt.HavePagesFile = true
	} else if !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("opening pages metadata file %q failed: %w", path.Join(imagePath, checkpointfiles.PagesMetadataFileName), err)
	} else {
		log.Infof("Using single checkpoint file for sandbox %q", s.ID)
	}
	return nil
}

// RestoreSubcontainer sends the restore call for a sub-container in the sandbox.
func (s *Sandbox) RestoreSubcontainer(spec *specs.Spec, conf *config.Config, cid string, stdios, goferFiles, goferFilestoreFiles []*os.File, devIOFile *os.File, goferMountConf []specutils.GoferMountConf) error {
	log.Debugf("Restore sub-container %q in sandbox %q, PID: %d", cid, s.ID, s.Pid.Load())

	if err := s.configureStdios(conf, stdios); err != nil {
		return err
	}
	s.fixPidns(spec)

	// The payload contains (in this specific order):
	// * stdin/stdout/stderr (optional: only present when not using TTY)
	// * The subcontainer's overlay filestore files (optional: only present when
	//   host file backed overlay is configured)
	// * Gofer files.
	payload := urpc.FilePayload{}
	payload.Files = append(payload.Files, stdios...)
	payload.Files = append(payload.Files, goferFilestoreFiles...)
	if devIOFile != nil {
		payload.Files = append(payload.Files, devIOFile)
	}
	payload.Files = append(payload.Files, goferFiles...)

	// Start running the container.
	args := sentryapi.StartArgs{
		Spec:                 spec,
		Conf:                 conf,
		CID:                  cid,
		NumGoferFilestoreFDs: len(goferFilestoreFiles),
		IsDevIoFilePresent:   devIOFile != nil,
		GoferMountConfs:      goferMountConf,
		FilePayload:          payload,
	}
	var reply sentryapi.RestoreReply
	if err := s.call(sentryapi.ContMgrRestoreSubcontainer, &args, &reply); err != nil {
		return fmt.Errorf("starting sub-container %v: %w", spec.Process.Args, err)
	}
	if !reply.KernelStarted {
		return nil
	}
	return s.applyAppCPULimit(cpuPhaseLifecycle)
}

// Processes retrieves the list of processes and associated metadata for a
// given container in this sandbox.
func (s *Sandbox) Processes(cid string) ([]*controlapi.Process, error) {
	log.Debugf("Getting processes for container %q in sandbox %q", cid, s.ID)
	var pl []*controlapi.Process
	if err := s.call(sentryapi.ContMgrProcesses, &cid, &pl); err != nil {
		return nil, fmt.Errorf("retrieving process data from sandbox: %v", err)
	}
	return pl, nil
}

// CreateTraceSession creates a new trace session.
func (s *Sandbox) CreateTraceSession(config *seccheck.SessionConfig, force bool) error {
	log.Debugf("Creating trace session in sandbox %q", s.ID)

	sinkFiles, err := seccheck.SetupSinks(config.Sinks)
	if err != nil {
		return err
	}
	defer func() {
		for _, f := range sinkFiles {
			_ = f.Close()
		}
	}()

	arg := sentryapi.CreateTraceSessionArgs{
		Config: *config,
		Force:  force,
		FilePayload: urpc.FilePayload{
			Files: sinkFiles,
		},
	}
	if err := s.call(sentryapi.ContMgrCreateTraceSession, &arg, nil); err != nil {
		return fmt.Errorf("creating trace session: %w", err)
	}
	return nil
}

// DeleteTraceSession deletes an existing trace session.
func (s *Sandbox) DeleteTraceSession(name string) error {
	log.Debugf("Deleting trace session %q in sandbox %q", name, s.ID)
	if err := s.call(sentryapi.ContMgrDeleteTraceSession, name, nil); err != nil {
		return fmt.Errorf("deleting trace session: %w", err)
	}
	return nil
}

// ListTraceSessions lists all trace sessions.
func (s *Sandbox) ListTraceSessions() ([]seccheck.SessionConfig, error) {
	log.Debugf("Listing trace sessions in sandbox %q", s.ID)
	var sessions []seccheck.SessionConfig
	if err := s.call(sentryapi.ContMgrListTraceSessions, nil, &sessions); err != nil {
		return nil, fmt.Errorf("listing trace session: %w", err)
	}
	return sessions, nil
}

// ProcfsDump collects and returns a procfs dump for the sandbox.
func (s *Sandbox) ProcfsDump() ([]procfs.ProcessProcfsDump, error) {
	log.Debugf("Procfs dump %q", s.ID)
	var procfsDump []procfs.ProcessProcfsDump
	if err := s.call(sentryapi.ContMgrProcfsDump, nil, &procfsDump); err != nil {
		return nil, fmt.Errorf("getting sandbox %q stacks: %w", s.ID, err)
	}
	return procfsDump, nil
}

// donateMemoryCgroupFiles donates the memory.current, memory.stat and, if
// swap is accounted, memory.swap.current files of the cgroup v2 at path, so
// that the Sentry may keep within the cgroup's limit (see
// kernel.SetMemoryLimits).
func donateMemoryCgroupFiles(donations *donation.Agency, path string) error {
	var files []*os.File
	for _, name := range []string{
		filepath.Join(path, "memory.current"),
		filepath.Join(path, "memory.stat"),
		// Missing where the kernel does not account swap to cgroups.
		filepath.Join(path, "memory.swap.current"),
	} {
		f, err := os.Open(name)
		if err != nil {
			if len(files) >= 2 {
				// The Sentry keeps a limit on memory alone without the rest.
				log.Infof("The Sentry will not see swap: %v", err)
				break
			}
			for _, f := range files {
				_ = f.Close()
			}
			return err
		}
		files = append(files, f)
	}
	donations.DonateAndClose("memory-current-fd", files[0])
	donations.DonateAndClose("memory-stat-fd", files[1])
	if len(files) > 2 {
		donations.DonateAndClose("memory-swap-current-fd", files[2])
	}
	return nil
}

// NewCGroup returns the sandbox's Cgroup, or an error if it does not have one.
func (s *Sandbox) NewCGroup() (cgroup.Cgroup, error) {
	return cgroup.NewFromPid(s.Pid.Load(), false /* useSystemd */)
}

// Execute runs the specified command in the container. It returns the PID of
// the newly created process.
func (s *Sandbox) Execute(conf *config.Config, args *controlapi.ExecArgs) (int32, error) {
	log.Debugf("Executing new process in container %q in sandbox %q", args.ContainerID, s.ID)

	// Stdios are those files which have an FD <= 2 in the process. We do not
	// want the ownership of other files to be changed by configureStdios.
	var stdios []*os.File
	for i, fd := range args.GuestFDs {
		if fd > 2 || i >= len(args.Files) {
			continue
		}
		stdios = append(stdios, args.Files[i])
	}

	if err := s.configureStdios(conf, stdios); err != nil {
		return 0, err
	}

	// Send a message to the sandbox control server to start the container.
	var pid int32
	if err := s.call(sentryapi.ContMgrExecuteAsync, args, &pid); err != nil {
		return 0, fmt.Errorf("executing command %q in sandbox: %w", args, err)
	}
	return pid, nil
}

// ResolveExecUser resolves, as Docker does, the user and groups that an exec
// in a container names, in the container's /etc/passwd and /etc/group (see
// boot.ResolveExecUserArgs). It returns false, and resolves nothing, if the
// Sentry is of a build without the call, which a newer runtime may run
// beside.
func (s *Sandbox) ResolveExecUser(args *boot.ResolveExecUserArgs) (specutils.ExecUser, bool, error) {
	conn, err := s.sandboxConnect()
	if err != nil {
		return specutils.ExecUser{}, false, err
	}
	defer conn.Close()
	var resolved specutils.ExecUser
	err = conn.Call(boot.ContMgrResolveExecUser, args, &resolved)
	if remote := (urpc.RemoteError{}); errors.As(err, &remote) && remote.Message == urpc.ErrUnknownMethod.Error() {
		return specutils.ExecUser{}, false, nil
	}
	if err != nil {
		return specutils.ExecUser{}, false, err
	}
	return resolved, true, nil
}

// Event retrieves stats about the sandbox such as memory and CPU utilization.
func (s *Sandbox) Event(cid string) (*sentryapi.EventOut, error) {
	log.Debugf("Getting events for container %q in sandbox %q", cid, s.ID)
	var e sentryapi.EventOut
	if err := s.call(sentryapi.ContMgrEvent, &cid, &e); err != nil {
		return nil, fmt.Errorf("retrieving event data from sandbox: %w", err)
	}
	return &e, nil
}

// PortForward starts port forwarding to the sandbox.
func (s *Sandbox) PortForward(opts *sentryapi.PortForwardOpts) error {
	log.Debugf("Requesting port forward for container %q in sandbox %q: %+v", opts.ContainerID, s.ID, opts)
	conn, err := s.sandboxConnect()
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := conn.Call(sentryapi.ContMgrPortForward, opts, nil); err != nil {
		return fmt.Errorf("port forwarding to sandbox: %v", err)
	}

	return nil
}

// PortForwardConnection is PortForward of opts.Files[0], a connected host
// stream socket of any family, which the Sentry reads and writes itself. It
// returns false, and does nothing, if the Sentry is of a build without the
// call, which a newer runtime may run beside.
func (s *Sandbox) PortForwardConnection(opts *sentryapi.PortForwardOpts) (bool, error) {
	log.Debugf("Requesting port forward of a connection for container %q in sandbox %q: %+v", opts.ContainerID, s.ID, opts)
	conn, err := s.sandboxConnect()
	if err != nil {
		return false, err
	}
	defer conn.Close()

	err = conn.Call(sentryapi.ContMgrPortForwardConnection, opts, nil)
	if remote := (urpc.RemoteError{}); errors.As(err, &remote) && remote.Message == urpc.ErrUnknownMethod.Error() {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("port forwarding a connection to sandbox: %v", err)
	}
	return true, nil
}

// SetRootDir sets the root directory from the current runsc invocation.
func (s *Sandbox) SetRootDir(rootDir string) {
	s.rootDir = rootDir
}

// GetControlSocketPath returns the control socket path for the sandbox.
func (s *Sandbox) GetControlSocketPath() string {
	return s.getControlSocketPath()
}

// getControlSocketPath gets the control socket path for the sandbox.
func (s *Sandbox) getControlSocketPath() string {
	err := unix.Access(s.ControlSocketPath, unix.F_OK)
	if err == nil {
		return s.ControlSocketPath
	}
	log.Infof("Failed to stat Sandbox.ControlSocketPath=%q: %v", s.ControlSocketPath, err)

	// Try to find the control socket in s.RootDir (in case RootDir has changed).
	if s.rootDir != "" {
		path := filepath.Join(s.rootDir, controlSocketName(s.ID))
		if unix.Access(path, unix.F_OK) == nil {
			log.Infof("Found a control socket in RootDir=%q", s.rootDir)
			return path
		}
	}

	// No control socket found.
	return ""
}

func (s *Sandbox) sandboxConnect() (*urpc.Client, error) {
	log.Debugf("Connecting to sandbox %q", s.ID)
	path := s.getControlSocketPath()
	if path == "" {
		return nil, fmt.Errorf("no control socket found for sandbox %q", s.ID)
	}
	path, cleanupPath, err := usableControlSocketPath(path)
	if err != nil {
		return nil, err
	}
	defer cleanupPath()
	conn, err := client.ConnectTo(path)
	if err != nil {
		return nil, s.connError(err)
	}
	return conn, nil
}

func (s *Sandbox) call(method string, arg, result any) error {
	conn, err := s.sandboxConnect()
	if err != nil {
		return err
	}
	defer conn.Close()

	return conn.Call(method, arg, result)
}

func (s *Sandbox) connError(err error) error {
	return fmt.Errorf("connecting to control server at PID %d: %v", s.Pid.Load(), err)
}

type sandboxProcessEnvOptions struct {
	sentryUsesCgo bool
}

func sandboxProcessEnv(conf *config.Config, opts sandboxProcessEnvOptions) []string {
	var env []string
	if conf.AllowRunAsCurrentUserWithoutChroot() {
		// --TESTONLY-unsafe-nonroot or --unsafe-no-host-isolation is set, so
		// keep env.
		env = os.Environ()
	} else {
		// Setting cmd.Env = nil causes cmd to inherit the current process's env.
		// Clear it, except for TMPDIR which must match the parent runsc process
		// because the sandbox uses os.TempDir() to set up its chroot.
		env = []string{}
		if tmpDir := os.Getenv("TMPDIR"); tmpDir != "" {
			env = append(env, "TMPDIR="+tmpDir)
		}
	}
	env = gvisorbinaries.WithEnforceRelease(env)
	if opts.sentryUsesCgo {
		// Platforms that use stub processes are not compatible with
		// the glibc rseq, because they unmap everything from a process
		// address space.
		env = append(env, "GLIBC_TUNABLES=glibc.pthread.rseq=0")
	}
	return env
}

// sentryExeFD is the FD at which the prewarmer inherits the Sentry binary.
// Must match `SENTRY_EXE_FD` in `runsc/prewarmer/prewarmer.c`.
// LINT.IfChange
const sentryExeFD = 3

// LINT.ThenChange(../prewarmer/prewarmer.c)

// createSandboxProcess starts the sandbox as a subprocess by running the "boot"
// command, passing in the bundle dir.
func (s *Sandbox) createSandboxProcess(conf *config.Config, args *Args) error {
	// Ensure we don't leak FDs to the sandbox process.
	if err := SetCloExeOnAllFDs(); err != nil {
		return fmt.Errorf("setting CLOEXEC on all FDs: %w", err)
	}

	donations := donation.Agency{}
	defer donations.Close()

	// pgalloc.MemoryFile (which provides application memory) sometimes briefly
	// mlock(2)s ranges of memory in order to fault in a large number of pages at
	// a time. Try to make RLIMIT_MEMLOCK unlimited so that it can do so. runsc
	// expects to run in a memory cgroup that limits its memory usage as
	// required.
	// This needs to be done before exec'ing the Sentry, as the Sentry
	// runs as an unprivileged user that will not be able to call `setrlimit`
	// by itself. Calling `setrlimit` here will have the side-effect of setting
	// the limit on the currently-running `runsc` process as well, but that
	// should be OK too.
	var rlim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &rlim); err != nil {
		log.Warningf("Failed to get RLIMIT_MEMLOCK: %v", err)
	} else if rlim.Cur != unix.RLIM_INFINITY || rlim.Max != unix.RLIM_INFINITY {
		rlim.Cur = unix.RLIM_INFINITY
		rlim.Max = unix.RLIM_INFINITY
		if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &rlim); err != nil {
			// We may not have CAP_SYS_RESOURCE, so this failure may be expected.
			log.Infof("Failed to set RLIMIT_MEMLOCK: %v", err)
		}
	}

	//
	// These flags must come BEFORE the "boot" command in cmd.Args.
	//

	// Open the log files to pass to the sandbox as FDs.
	if err := donations.DonateLogFile("log-fd", conf.LogFilename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, &log.DefaultFileOpts{}); err != nil {
		return fmt.Errorf("failed to opening or donating log file %q: %w", conf.LogFilename, err)
	}
	lfOpts := &specutils.LogFileOpts{
		SandboxID: s.ID,
		CID:       s.ID,
		Command:   "boot",
		Timestamp: s.StartTime,
		Test:      specutils.TestName(conf, args.Spec),
	}
	if specutils.IsDebugCommand(conf, "boot") {
		if err := donations.DonateDebugLogFile("debug-log-fd", conf.DebugLog, lfOpts); err != nil {
			return fmt.Errorf("donating debug log file: %w", err)
		}
	}
	lfOpts.Command = "panic"
	if err := donations.DonateDebugLogFile("panic-log-fd", conf.PanicLog, lfOpts); err != nil {
		return fmt.Errorf("donating panic log file: %w", err)
	}
	covFilename := conf.CoverageReport
	if covFilename == "" {
		covFilename = os.Getenv("GO_COVERAGE_FILE")
	}
	if covFilename != "" && coverage.Available() {
		lfOpts.Command = "cov"
		if err := donations.DonateDebugLogFile("coverage-fd", covFilename, lfOpts); err != nil {
			return fmt.Errorf("donating coverage log file: %w", err)
		}
	}
	lfOpts.Command = "boot" // Revert command to "boot".

	sentryBin := sentryBinary(conf)
	// runsc cannot tell whether the Sentry sidecar uses cgo, so assume it
	// does if runsc does: race builds pair a race runsc with a race Sentry.
	// Caveats: a cgo runsc booting a pure Sentry (e.g. a cgo test binary)
	// sets GLIBC_TUNABLES needlessly, which is harmless. A pure runsc
	// booting a cgo Sentry other than the plugin stack does not set it,
	// so that Sentry's stubs would crash; no build pairs them today.
	sentryUsesCgo := config.CgoEnabled
	if conf.Network == config.NetworkPlugin {
		sentryUsesCgo = true
	}
	bootBinPath, err := sentryBin.Path()
	if err != nil {
		return fmt.Errorf("sidecar %q not usable: %w", sentryBin.Name, err)
	}
	log.Infof("Sidecar %q found: booting sandbox with %s", sentryBin.Name, bootBinPath)
	// Open with `O_PATH`, which is sufficient for exec and makes the FD
	// effectively execute-only (no read/write).
	bootBin, err := os.OpenFile(bootBinPath, pathOnlyFlag, 0)
	if err != nil {
		return fmt.Errorf("cannot open boot binary %q: %w", bootBinPath, err)
	}
	defer bootBin.Close()
	// Without the prewarmer, as in a ttcd built without the sidecars it
	// carries, the boot binary runs directly, and its FD table grows as it
	// needs to.
	cmdPath := bootBinPath
	if prewarmerPath, err := gvisorbinaries.GvisorSentryPrewarmer.Path(); err == nil {
		log.Infof("Sidecar %q found: prepending Sentry boot command with %s", gvisorbinaries.GvisorSentryPrewarmer.Name, prewarmerPath)
		cmdPath = prewarmerPath
	} else {
		log.Infof("Sidecar %q not usable (%v): executing the boot binary directly", gvisorbinaries.GvisorSentryPrewarmer.Name, err)
	}

	// Relay all the config flags to the sandbox process.
	cmd := exec.Command(cmdPath, conf.ToFlags()...)
	// The prewarmer execs the boot binary at FD `sentryExeFD`; without it,
	// the FD keeps the donated FDs' numbers.
	cmd.ExtraFiles = []*os.File{bootBin}
	cmd.SysProcAttr = &unix.SysProcAttr{
		// Detach from this session, otherwise cmd will get SIGHUP and SIGCONT
		// when re-parented.
		Setsid: true,
	}
	setCloneIntoCgroup(cmd.SysProcAttr, args.CloneIntoCgroupFD)

	// A Sentry hosts the entire TTC sandbox family, not one host process per
	// guest PID. Give its host-visible command line the stable family name.
	cmd.Args[0] = sandboxProcessArgv0(args.Spec, s.ID)

	// Transfer FDs that need to be present before the "boot" command.
	nextFD := donations.Transfer(cmd, sentryExeFD+1)

	// Add the "boot" command to the args.
	//
	// All flags after this must be for the boot command
	cmd.Args = append(cmd.Args, "boot", "--bundle="+args.BundleDir)
	if args.NoRootContainer {
		cmd.Args = append(cmd.Args, "--no-root-container")
	}

	cmd.Env = sandboxProcessEnv(conf, sandboxProcessEnvOptions{
		sentryUsesCgo: sentryUsesCgo,
	})

	// If there is a gofer, sends all socket ends to the sandbox.
	donations.DonateAndClose("io-fds", args.IOFiles...)
	donations.DonateAndClose("dev-io-fd", args.DevIOFile)
	donations.DonateAndClose("gofer-filestore-fds", args.GoferFilestoreFiles...)
	donations.DonateAndClose("mounts-fd", args.MountsFile)
	var pinRing *os.File
	if _, err := gvisorbinaries.FDParking.Path(); err != nil {
		log.Warningf("Sidecar %q not found or usable (%v). This slows down gVisor sandbox teardown.", gvisorbinaries.FDParking.Name, err)
	} else if ring, err := pinring.NewDisabledIOURing(); err != nil {
		log.Warningf("Cannot create disabled io_uring ring: %v. This slows down gVisor sandbox teardown.", err)
	} else {
		pinRing = ring
		defer pinRing.Close()
		donations.Donate("pin-ring-fd", pinRing)
	}
	if err := donations.DonateLogFile("user-log-fd", args.UserLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, lfOpts); err != nil {
		return err
	}
	// A flag of the boot command, as the user log is.
	if err := donations.DonateLogFile("warning-log-fd", conf.WarningLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, &log.DefaultFileOpts{}); err != nil {
		return fmt.Errorf("donating warning log file %q: %w", conf.WarningLog, err)
	}
	if err := profile.DonateProfileFDs(conf, &donations, false /* isGofer */, lfOpts); err != nil {
		return fmt.Errorf("donating profile FDs: %w", err)
	}
	if err := donations.DonateLogFile("final-metrics-log-fd", conf.FinalMetricsLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, lfOpts); err != nil {
		return fmt.Errorf("donating final metrics log file: %w", err)
	}
	rootfsTarPath := specutils.RootfsTarUpperPath(args.Spec)
	if err := donations.DonateLogFile("rootfs-upper-tar-fd", rootfsTarPath, rootfsUpperTarFlags(rootfsTarPath), lfOpts); err != nil {
		return fmt.Errorf("donating rootfs tar file: %w", err)
	}
	volumeRepositories, err := specutils.TTCVolumeRepositories(args.Spec)
	if err != nil {
		return err
	}
	for _, repository := range volumeRepositories {
		dir, err := os.Open(repository.Path)
		if err != nil {
			return fmt.Errorf("opening TTC volume repository for source %q: %w", repository.Source, err)
		}
		info, err := dir.Stat()
		if err != nil || !info.IsDir() {
			dir.Close()
			if err != nil {
				return fmt.Errorf("stating TTC volume repository for source %q: %w", repository.Source, err)
			}
			return fmt.Errorf("TTC volume repository for source %q is not a directory", repository.Source)
		}
		donations.DonateAndClose("ttc-volume-fds", dir)
	}
	if conf.GFX {
		// The Sentry asks the renderers' broker for GPU renderers over this
		// connection, since it starts no processes of its own.
		broker, err := dialGFXBroker(conf.GFXBroker)
		if err != nil {
			return err
		}
		donations.DonateAndClose("ttc-gfx-fd", broker)
	}
	finalMountPaths, err := specutils.MountTarOnExitPaths(args.Spec)
	if err != nil {
		return err
	}
	for _, target := range finalMountPaths {
		archive, err := os.OpenFile(target.Path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return fmt.Errorf("opening final tar output for mount %q: %w", target.Source, err)
		}
		donations.DonateAndClose("mount-tar-on-exit-fds", archive)
		ready, err := os.OpenFile(target.ReadyPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return fmt.Errorf("opening final tar marker for mount %q: %w", target.Source, err)
		}
		donations.DonateAndClose("mount-tar-on-exit-ready-fds", ready)
	}

	// Pass gofer mount configs.
	if len(args.GoferMountConfs) > 0 {
		cmd.Args = append(cmd.Args, "--gofer-mount-confs="+args.GoferMountConfs.String())
	}

	// Create a socket for the control server and donate it to the sandbox.
	controlSocketPath, sockFD, err := createControlSocket(conf.RootDir, s.ID)
	if err != nil {
		return fmt.Errorf("failed to create control socket: %v", err)
	}
	s.ControlSocketPath = controlSocketPath
	log.Infof("Control socket path: %q", s.ControlSocketPath)
	donations.DonateAndClose("controller-fd", os.NewFile(uintptr(sockFD), "control_server_socket"))

	donations.Donate("spec-fd", args.SpecFile)

	if err := donations.DonateLogFile("pod-init-config-fd", conf.PodInitConfig, os.O_RDONLY, lfOpts); err != nil {
		return err
	}
	donations.DonateAndClose("sink-fds", args.SinkFiles...)

	if len(conf.TestOnlyAutosaveImagePath) != 0 {
		files, err := createSaveFiles(conf.TestOnlyAutosaveImagePath, false, statefile.CompressionLevelFlateBestSpeed)
		if err != nil {
			return fmt.Errorf("failed to create auto save files: %w", err)
		}
		donations.DonateAndClose("save-fds", files...)
	}

	fsRestorePaths := slices.DeleteFunc(slices.Clone(args.FSRestoreImagePaths), func(p string) bool { return p == "" })
	if len(fsRestorePaths) > 0 {
		s.FSRestore = true
		files, err := s.openFSRestoreFiles(conf, fsRestorePaths, args.FSRestoreDirect, cmd)
		if err != nil {
			return fmt.Errorf("failed to open filesystem checkpoint files: %w", err)
		}
		donations.DonateAndClose("fs-restore-fds", files...)
	}

	if err := s.maybeConfigureSandboxProcessForWorkloadTriggerSave(conf, args, cmd, &donations); err != nil {
		return err
	}
	if err := s.maybeConfigureSandboxProcessForWorkloadTriggerFSSave(conf, args, cmd, &donations); err != nil {
		return err
	}

	gPlatform, err := platformdesc.Lookup(conf.Platform)
	if err != nil {
		return fmt.Errorf("cannot look up platform: %w", err)
	}
	if deviceFile, err := gPlatform.OpenDevice(conf.PlatformDeviceFor(conf.Platform)); err != nil {
		return fmt.Errorf("opening device file for platform %q: %v", conf.Platform, err)
	} else if deviceFile != nil {
		donations.DonateAndClose("device-fd", deviceFile.ReleaseToFile("device file"))
	}

	// The Go runtime keeps its cgroup's CPU limit file open for the lifetime
	// of the process to keep GOMAXPROCS in sync with the limit. The sentry
	// sets GOMAXPROCS itself, so do not hold a host FD that it does not need.
	godebug := []string{"containermaxprocs=0"}
	// TODO(b/151157106): syscall tests fail by timeout if asyncpreemptoff
	// isn't set.
	if conf.Platform == "kvm" || conf.Platform == "slimvm" {
		godebug = append(godebug, "asyncpreemptoff=1")
	}
	if conf.Network == config.NetworkPlugin {
		godebug = append(godebug, "cgocheck=0")
	}
	// Go only reads the first GODEBUG variable in the environment.
	cmd.Env = append(cmd.Env, "GODEBUG="+strings.Join(godebug, ","))

	// nss is the set of namespaces to join or create before starting the sandbox
	// process. Mount, IPC and UTS namespaces from the host are not used as they
	// are virtualized inside the sandbox. Be paranoid and run inside an empty
	// namespace for these. Don't unshare cgroup because sandbox is added to a
	// cgroup in the caller's namespace.
	log.Infof("Sandbox will be started in new mount, IPC and UTS namespaces")
	nss := []specs.LinuxNamespace{
		{Type: specs.IPCNamespace},
		{Type: specs.MountNamespace},
		{Type: specs.UTSNamespace},
		{Type: specs.PIDNamespace},
	}

	if specutils.NVProxyEnabled(args.Spec, conf) {
		version, err := getNvproxyDriverVersion(conf)
		if err != nil {
			return fmt.Errorf("failed to get Nvidia driver version: %w", err)
		}
		cmd.Args = append(cmd.Args, "--nvidia-driver-version="+version)
	}

	// Joins the network namespace if network is enabled. the sandbox talks
	// directly to the host network, which may have been configured in the
	// namespace.
	if ns, ok := specutils.GetNS(specs.NetworkNamespace, args.Spec); ok && conf.Network != config.NetworkNone && conf.Network != config.NetworkTimeTravel {
		log.Infof("Sandbox will be started in the container's network namespace: %+v", ns)
		nss = append(nss, ns)
	} else if sandboxUsesHostNetworkNamespace(conf) {
		log.Infof("Sandbox will be started in the host network namespace")
	} else {
		log.Infof("Sandbox will be started in new network namespace")
		nss = append(nss, specs.LinuxNamespace{Type: specs.NetworkNamespace})
	}

	// These are set to the uid/gid that the sandbox process will use. May be
	// overridden below.
	s.UID = os.Getuid()
	s.GID = os.Getgid()

	// User namespace depends on the network type or whether access to the host
	// filesystem is required. These features require to run inside the user
	// namespace specified in the spec or the current namespace if none is
	// configured.
	rootlessEUID := unix.Geteuid() != 0
	setUserMappings := false
	if conf.UnsafeNoHostIsolation {
		nss = nil
		log.Warningf("Starting sandbox without host namespace or chroot isolation")
	} else if conf.Network == config.NetworkHost || conf.DirectFS {
		if userns, ok := specutils.GetNS(specs.UserNamespace, args.Spec); ok {
			log.Infof("Sandbox will be started in container's user namespace: %+v", userns)
			nss = append(nss, userns)
			if rootlessEUID {
				if CanUseUnprivilegedMapping(args.Spec) {
					specutils.SetUIDGIDMappings(cmd, args.Spec)
					if err := disableSetgroupsForIDMapping(cmd); err != nil {
						return err
					}
				} else {
					setUserMappings = true
				}
				syncFile, err := ConfigureCmdForRootless(cmd, &donations)
				if err != nil {
					return err
				}
				defer syncFile.Close()
				uid, gid := SandboxUserGroupIDs(args.Spec)
				if uid != 0 {
					cmd.Args = append(cmd.Args, fmt.Sprintf("--uid=%d", uid))
				}
				if gid != 0 {
					cmd.Args = append(cmd.Args, fmt.Sprintf("--gid=%d", gid))
				}
			} else {
				specutils.SetUIDGIDMappings(cmd, args.Spec)
				// We need to set UID and GID to have capabilities in a new user namespace.
				if err := setCommandCredential(cmd, 0, 0); err != nil {
					return err
				}
			}
		} else {
			if rootlessEUID {
				return fmt.Errorf("unable to run a rootless container without userns")
			}
			log.Infof("Sandbox will be started in the current user namespace")
		}
		// When running in the caller's defined user namespace, apply the same
		// capabilities to the sandbox process to ensure it abides to the same
		// rules.
		cmd.Args = append(cmd.Args, "--apply-caps=true")

		// If we have CAP_SYS_ADMIN, we can create an empty chroot and
		// bind-mount the executable inside it.
		if conf.AllowRunAsCurrentUserWithoutChroot() {
			log.Warningf("Running sandbox in test mode without chroot. This is only safe in tests!")
		} else if specutils.HasCapabilities(capability.CAP_SYS_ADMIN) || rootlessEUID {
			log.Infof("Sandbox will be started in minimal chroot")
			cmd.Args = append(cmd.Args, "--setup-root")
			if err := donateProcUmounter(conf, &donations); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("can't run sandbox process in minimal chroot since we don't have CAP_SYS_ADMIN")
		}
	} else {
		// If we have CAP_SETUID and CAP_SETGID, then we can also run
		// as user nobody.
		if conf.AllowRunAsCurrentUserWithoutChroot() {
			log.Warningf("Running sandbox in test mode as current user (uid=%d gid=%d). This is only safe in tests!", os.Getuid(), os.Getgid())
			log.Warningf("Running sandbox in test mode without chroot. This is only safe in tests!")
		} else if rootlessEUID || specutils.HasCapabilities(capability.CAP_SETUID, capability.CAP_SETGID) {
			log.Infof("Sandbox will be started in new user namespace")
			nss = append(nss, specs.LinuxNamespace{Type: specs.UserNamespace})
			cmd.Args = append(cmd.Args, "--setup-root")
			if err := donateProcUmounter(conf, &donations); err != nil {
				return err
			}

			const nobody = 65534
			sandboxID := uint32(nobody)
			legacyUserNamespaceRoot := false
			if rootlessEUID || conf.Rootless {
				kernelVersion, err := hostos.KernelVersion()
				if err != nil {
					return fmt.Errorf("checking host kernel version for rootless sandbox credentials: %w", err)
				}
				if kernelVersion.LessThan(4, 3) {
					// Ambient capabilities were added in Linux 4.3. On older
					// kernels, execute as root inside the new user namespace
					// so that the sandbox retains the capabilities it needs
					// across exec. UID 0 remains mapped only to the caller's
					// unprivileged host UID.
					sandboxID = 0
					legacyUserNamespaceRoot = true
					log.Warningf("Host kernel %s predates ambient capabilities; starting the sandbox as root inside its private user namespace", kernelVersion)
				}
			}
			if rootlessEUID || conf.Rootless {
				log.Infof("Rootless mode: sandbox will run as uid %d inside user namespace, mapped to the current user, uid: %d, gid: %d", sandboxID, os.Getuid(), os.Getgid())
			} else {
				// Map nobody in the new namespace to nobody in the parent namespace.
				s.UID = nobody
				s.GID = nobody
			}

			// Set credentials inside the new user namespace.
			if err := configureSandboxIDMapping(cmd, sandboxID, s.UID, s.GID); err != nil {
				return err
			}

			// A sandbox process will construct an empty root for itself, so it has
			// to have CAP_SYS_ADMIN and CAP_SYS_CHROOT capabilities.
			if !legacyUserNamespaceRoot {
				if err := addChrootAmbientCapabilities(cmd, gPlatform.Requirements.RequiresCapSysPtrace); err != nil {
					return err
				}
			}
		} else {
			return fmt.Errorf("can't run sandbox process as user nobody since we don't have CAP_SETUID or CAP_SETGID")
		}
	}

	// The current process' stdio must be passed to the application via the
	// --stdio-fds flag. The stdio of the sandbox process itself must not
	// be connected to the same FDs, otherwise we risk leaking sandbox
	// errors to the application, so we set the sandbox stdio to nil,
	// causing them to read/write from the null device.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	var stdios [3]*os.File

	// If the console control socket file is provided, then create a new
	// pty master/replica pair and set the TTY on the sandbox process.
	if args.Spec.Process != nil && args.Spec.Process.Terminal && args.ConsoleSocket != "" {
		// console.NewWithSocket will send the master on the given
		// socket, and return the replica.
		tty, err := console.NewWithSocket(args.ConsoleSocket)
		if err != nil {
			return fmt.Errorf("setting up console with socket %q: %v", args.ConsoleSocket, err)
		}
		defer tty.Close()

		// Set the TTY as a controlling TTY on the sandbox process.
		cmd.SysProcAttr.Setctty = true

		// Inconveniently, the Ctty must be the FD in the *child* process's FD
		// table. So transfer all files we have so far and make sure the next file
		// added to donations is stdin.
		//
		// See https://github.com/golang/go/issues/29458.
		nextFD = donations.Transfer(cmd, nextFD)
		cmd.SysProcAttr.Ctty = nextFD

		// Pass the tty as all stdio fds to sandbox.
		stdios[0] = tty
		stdios[1] = tty
		stdios[2] = tty

		if conf.Debug {
			// If debugging, send the boot process stdio to the
			// TTY, so that it is easier to find.
			cmd.Stdin = tty
			cmd.Stdout = tty
			cmd.Stderr = tty
		}
	} else {
		// If not using a console, pass our current stdio as the
		// container stdio via flags.
		stdios[0] = os.Stdin
		stdios[1] = os.Stdout
		stdios[2] = os.Stderr

		if conf.Debug {
			// If debugging, send the boot process stdio to the
			// this process' stdio, so that is is easier to find.
			cmd.Stdin = os.Stdin
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
	}
	if err := s.configureStdios(conf, stdios[:]); err != nil {
		return fmt.Errorf("configuring stdios: %w", err)
	}
	// Note: this must be done right after "cmd.SysProcAttr.Ctty" is set above
	// because it relies on stdin being the next FD donated.
	donations.Donate("stdio-fds", stdios[:]...)
	if conf.ProfilingMetricsLog == "-" {
		donations.Donate("profiling-metrics-fd", stdios[1])
		cmd.Args = append(cmd.Args, "--profiling-metrics-fd-lossy=true")
	} else if conf.ProfilingMetricsLog != "" {
		lfOpts.Command = "metrics"
		if err := donations.DonateDebugLogFile("profiling-metrics-fd", conf.ProfilingMetricsLog, lfOpts); err != nil {
			return err
		}
		lfOpts.Command = "boot"
		cmd.Args = append(cmd.Args, "--profiling-metrics-fd-lossy=false")
	}

	totalSysMem, err := hostos.TotalSystemMemory()
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, "--total-host-memory", strconv.FormatUint(totalSysMem, 10))

	mem := totalSysMem
	if args.Spec != nil && args.Spec.Linux != nil && args.Spec.Linux.Resources != nil && args.Spec.Linux.Resources.Memory != nil {
		if limit := args.Spec.Linux.Resources.Memory.Limit; limit != nil && *limit > 0 && uint64(*limit) < mem {
			mem = uint64(*limit)
		}
	}
	if s.CgroupJSON.Cgroup != nil {
		cgCPUNum := cgroupCPUNum(s.CgroupJSON.Cgroup)
		cpuNum, cpuQuota, cpuPeriod, err := calculateCPUNum(s.CgroupJSON.Cgroup, cgCPUNum, s.CPULimits, conf.CPUNumFromQuota)
		if err != nil {
			return err
		}
		cmd.Args = append(cmd.Args, "--cpu-num", strconv.Itoa(cpuNum))
		if s.CPULimits != nil {
			cmd.Args = append(cmd.Args, "--lifecycle-cpu-num", strconv.Itoa(s.CPULimits.lifecycleCPUNum(cgCPUNum)))
		}
		cmd.Env = append(cmd.Env, "GOMAXPROCS="+strconv.Itoa(cpuNum))
		if cpuQuota > 0 {
			cmd.Args = append(cmd.Args, "--cpu-quota", strconv.FormatInt(cpuQuota, 10))
		}
		if cpuPeriod > 0 {
			cmd.Args = append(cmd.Args, "--cpu-period", strconv.FormatInt(cpuPeriod, 10))
		}

		memLimit, err := s.CgroupJSON.Cgroup.MemoryLimit()
		if err != nil {
			return fmt.Errorf("getting memory limit from cgroups: %v", err)
		}
		if memLimit < mem {
			mem = memLimit
		}
		if conf.SentryOOMKill {
			if err := donateMemoryCgroupFiles(&donations, s.CgroupJSON.Cgroup.MakePath("memory")); err != nil {
				log.Warningf("The host will keep sandbox %q within its memory limit, as the Sentry cannot read its cgroup: %v", s.ID, err)
			}
		}
	}
	if conf.SentryOOMKill {
		// The cgroups holding the sandbox's, or the sandbox if it has none,
		// and the host itself may run out of memory first, when the host
		// kills the Sentry, holding the most.
		own := ""
		if s.CgroupJSON.Cgroup != nil {
			own = s.CgroupJSON.Cgroup.MakePath("memory")
		}
		donateEnclosingMemoryCgroup(&donations, cmd, own)
		donateHostMeminfo(&donations)
	}
	cmd.Args = append(cmd.Args, "--total-memory", strconv.FormatUint(mem, 10))

	if args.Attached {
		// Kill sandbox if parent process exits in attached mode.
		setCommandParentDeathSignal(cmd)
		// Tells boot that any process it creates must have pdeathsig set.
		cmd.Args = append(cmd.Args, "--attached")
	}

	if args.ExecFile != nil {
		donations.Donate("exec-fd", args.ExecFile)
	}

	nextFD = donations.Transfer(cmd, nextFD)

	_ = donation.DonateAndTransferCustomFiles(cmd, nextFD, args.PassFiles)

	// Add container ID as the last argument.
	cmd.Args = append(cmd.Args, s.ID)

	donation.LogDonations(cmd)
	log.Debugf("Starting sandbox: %s %v", cmd.Path, cmd.Args)
	log.Debugf("SysProcAttr: %+v", cmd.SysProcAttr)
	if err := startSandboxProcess(cmd, nss); err != nil {
		err := fmt.Errorf("starting sandbox: %v", err)
		// If the sandbox failed to start, it may be because the binary
		// permissions were incorrect. Check the bits and return a more helpful
		// error message.
		//
		// NOTE: The error message is checked because error types are lost over
		// rpc calls.
		if strings.Contains(err.Error(), unix.EACCES.Error()) {
			if permsErr := checkBinaryPermissions(conf); permsErr != nil {
				return fmt.Errorf("%v: %v", err, permsErr)
			}
		}
		return err
	}
	s.OriginalOOMScoreAdj, err = specutils.GetOOMScoreAdj(cmd.Process.Pid)
	if err != nil {
		return err
	}
	if setUserMappings {
		if err := SetUserMappings(args.Spec, cmd.Process.Pid); err != nil {
			return err
		}
	}

	s.child = true
	s.Pid.Store(cmd.Process.Pid)
	if s.PidIdentity, err = specutils.ProcessIdentity(cmd.Process.Pid); err != nil {
		return err
	}
	log.Infof("Sandbox started, PID: %d", cmd.Process.Pid)

	if pinRing != nil {
		if err := spawnFDParking(pinRing, cmd.Process.Pid); err != nil {
			log.Warningf("Cannot spawn sidecar %q: %v. This slows down gVisor sandbox teardown.", gvisorbinaries.FDParking.Name, err)
		}
	}
	return nil
}

// donateProcUmounter donates the /proc unmounter sidecar binary to a sandbox
// process that sets up its own root, which spawns it unless it runs rootless.
func donateProcUmounter(conf *config.Config, donations *donation.Agency) error {
	if conf.Rootless {
		return nil
	}
	b := &gvisorbinaries.ProcUmounter
	p, err := b.Path()
	if err != nil {
		return fmt.Errorf("sidecar %q not usable: %w", b.Name, err)
	}
	f, err := os.OpenFile(p, pathOnlyFlag, 0)
	if err != nil {
		return fmt.Errorf("cannot open %q: %w", p, err)
	}
	donations.DonateAndClose("proc-umounter-fd", f)
	return nil
}

// spawnFDParking starts the runsc-fd-parking sidecar, which holds
// `ring` until the sandbox process `pid` has exited and thus keeps the
// sandbox from being the last ref holder of the FDs pinned into the ring.
// See `//pkg/pinring` and `//runsc/fdparking`.
func spawnFDParking(ring *os.File, pid int) error {
	pidfd, err := pidfdOpen(pid)
	if err != nil {
		return fmt.Errorf("pidfd_open(%d): %w", pid, err)
	}
	defer unix.Close(pidfd)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return fmt.Errorf("cannot open %s: %w", os.DevNull, err)
	}
	defer devNull.Close()
	parkingPid, err := gvisorbinaries.FDParking.ForkExec(gvisorbinaries.Options{
		// FDs 3 (sandbox pidfd) and 4 (pin ring) are what the
		// `//runsc/fdparking` binary expects.
		Files: []uintptr{devNull.Fd(), devNull.Fd(), devNull.Fd(), uintptr(pidfd), ring.Fd()},
		// The sidecar must outlive this process and not die with its session.
		SysProcAttr: &unix.SysProcAttr{Setsid: true},
	})
	if err != nil {
		return fmt.Errorf("cannot fork/exec: %w", err)
	}
	log.Infof("FD parking sidecar started, PID: %d", parkingPid)
	go func() {
		// Reap in case it does for some reason.
		for {
			if _, err := unix.Wait4(parkingPid, nil, 0, nil); err != unix.EINTR {
				return
			}
		}
	}()
	return nil
}

// sandboxUsesHostNetworkNamespace reports whether host sockets created by the
// Sentry must use the caller's network namespace. TTC NAT terminates guest
// connections in the Sentry and creates corresponding host sockets, so putting
// the Sentry in an otherwise empty network namespace makes every outbound flow
// unreachable. Guest processes still see only the in-process TTC netstack.
func sandboxUsesHostNetworkNamespace(conf *config.Config) bool {
	return conf.Network == config.NetworkHost ||
		(conf.Network == config.NetworkTimeTravel && conf.TimeTravelNetworkNAT)
}

// cgroupCPUNum returns the number of CPUs that `cg` can run on.
func cgroupCPUNum(cg cgroup.Cgroup) int {
	cpuNum, err := cg.NumCPU()
	if err != nil {
		log.Warningf("Failed to get cpu count from cgroups: %v. Falling back to runtime.NumCPU()", err)
		return runtime.NumCPU()
	}
	return cpuNum
}

// calculateCPUNum calculates the number of CPUs to configure for the sandbox,
// out of the `cgCPUNum` CPUs that `cg` can run on, along with the cgroup CPU
// quota and period.
// `limits`, if set, holds the application CPU limit, which `cg` does not have
// yet.
func calculateCPUNum(cg cgroup.Cgroup, cgCPUNum int, limits *CPULimits, cpuNumFromQuota bool) (int, int64, int64, error) {
	cpuNum := cgCPUNum
	var cpuQuota, cpuPeriod int64
	if limits != nil {
		cpuQuota, cpuPeriod = *limits.App.Quota, int64(*limits.App.Period)
	} else {
		var err error
		if cpuQuota, err = cg.CPUQuota(); err != nil {
			return 0, 0, 0, fmt.Errorf("getting raw cpu quota from cgroups: %v", err)
		}
		if cpuPeriod, err = cg.CPUPeriod(); err != nil {
			return 0, 0, 0, fmt.Errorf("getting raw cpu period from cgroups: %v", err)
		}
	}
	if cpuNumFromQuota && cpuQuota > 0 && cpuPeriod > 0 {
		// Dropping below 2 CPUs can trigger application to disable
		// locks that can lead do hard to debug errors, so just
		// leaving two cores as reasonable default.
		const minCPUs = 2

		quota := float64(cpuQuota) / float64(cpuPeriod)
		if n := int(math.Ceil(quota)); n > 0 {
			if n < minCPUs {
				n = minCPUs
			}
			if n < cpuNum {
				// Only lower the cpu number.
				cpuNum = n
			}
		}
	}
	return cpuNum, cpuQuota, cpuPeriod, nil
}

func rootMappedInContainer(IDMap []specs.LinuxIDMapping) bool {
	for _, idMap := range IDMap {
		if idMap.ContainerID == 0 {
			return true
		}
	}
	return false
}

func SandboxUserGroupIDs(spec *specs.Spec) (uint32, uint32) {
	uid := uint32(0)
	gid := uint32(0)

	if spec.Process == nil {
		return uid, gid
	}

	if !rootMappedInContainer(spec.Linux.UIDMappings) {
		uid = spec.Process.User.UID
	}

	if !rootMappedInContainer(spec.Linux.GIDMappings) {
		gid = spec.Process.User.GID
	}

	return uid, gid
}

// Wait waits for the containerized process to exit, and returns its WaitStatus.
func (s *Sandbox) Wait(cid string) (unix.WaitStatus, error) {
	log.Debugf("Waiting for container %q in sandbox %q", cid, s.ID)

	if conn, err := s.sandboxConnect(); err != nil {
		// The sandbox may have exited while before we had a chance to wait on it.
		// There is nothing we can do for subcontainers. For the init container, we
		// can try to get the sandbox exit code.
		if !s.IsRootContainer(cid) {
			return unix.WaitStatus(0), err
		}
		log.Warningf("Wait on container %q failed: %v. Will try waiting on the sandbox process instead.", cid, err)
	} else {
		defer conn.Close()

		// Try the Wait RPC to the sandbox.
		var ws unix.WaitStatus
		err = conn.Call(sentryapi.ContMgrWait, &cid, &ws)
		conn.Close()
		if err == nil {
			if s.IsRootContainer(cid) {
				if err := s.switchCPULimit(cpuPhaseApp, cpuPhaseLifecycle); err != nil {
					log.Warningf("[Lifecycle CPU] Sandbox teardown after root container exit will run under the application CPU limit: %v. This slows down gVisor teardown.", err)
				}
				if err := s.waitForStopped(); err != nil {
					return unix.WaitStatus(0), err
				}
			}
			// It worked!
			return ws, nil
		}
		// See comment above.
		if !s.IsRootContainer(cid) {
			return unix.WaitStatus(0), err
		}

		// The sandbox may have exited after we connected, but before
		// or during the Wait RPC.
		log.Warningf("Wait RPC to container %q failed: %v. Will try waiting on the sandbox process instead.", cid, err)
	}

	// The sandbox may have already exited, or exited while handling the Wait RPC.
	// The best we can do is ask Linux what the sandbox exit status was, since in
	// most cases that will be the same as the container exit status.
	if err := s.waitForStopped(); err != nil {
		return unix.WaitStatus(0), err
	}
	if !s.child {
		if s.NoRootContainer && s.IsRootContainer(cid) {
			return unix.WaitStatus(0), nil
		}
		return unix.WaitStatus(0), fmt.Errorf("sandbox no longer running and its exit status is unavailable")
	}

	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return s.status, nil
}

// WaitPID waits for process 'pid' in the container's sandbox and returns its
// WaitStatus.
func (s *Sandbox) WaitPID(cid string, pid int32) (unix.WaitStatus, error) {
	log.Debugf("Waiting for PID %d in sandbox %q", pid, s.ID)
	var ws unix.WaitStatus
	args := &sentryapi.WaitPIDArgs{
		PID: pid,
		CID: cid,
	}
	if err := s.call(sentryapi.ContMgrWaitPID, args, &ws); err != nil {
		return ws, fmt.Errorf("waiting on PID %d in sandbox %q: %w", pid, s.ID, err)
	}
	return ws, nil
}

// WaitCheckpoint waits for the Kernel to have been successfully checkpointed.
func (s *Sandbox) WaitCheckpoint() error {
	log.Debugf("Waiting for checkpoint to complete in sandbox %q", s.ID)
	return s.call(sentryapi.ContMgrWaitCheckpoint, nil, nil)
}

// WaitRestore waits for the Kernel to have been successfully restored.
func (s *Sandbox) WaitRestore() error {
	log.Debugf("Waiting for restore to complete in sandbox %q", s.ID)
	return s.call(sentryapi.ContMgrWaitRestore, nil, nil)
}

// WaitFSCheckpoint waits for a filesystem checkpoint to have successfully been
// saved.
func (s *Sandbox) WaitFSCheckpoint() error {
	log.Debugf("Waiting for filesystem checkpoint to complete in sandbox %q", s.ID)
	return s.call(sentryapi.ContMgrWaitFSCheckpoint, nil, nil)
}

// WaitFSRestore waits for filesystems to have been successfully restored from
// checkpoint.
func (s *Sandbox) WaitFSRestore(cid string) error {
	log.Debugf("Waiting for filesystem restore to complete in container %q in sandbox %q", cid, s.ID)
	args := sentryapi.WaitFSRestoreArgs{
		CID: cid,
	}
	return s.call(sentryapi.ContMgrWaitFSRestore, &args, nil)
}

// IsRootContainer returns true if the specified container ID belongs to the
// root container.
func (s *Sandbox) IsRootContainer(cid string) bool {
	return s.ID == cid
}

// Destroy frees all resources associated with the sandbox. It fails fast and
// is idempotent.
func (s *Sandbox) destroy() error {
	log.Debugf("Destroying sandbox %q", s.ID)
	// Only delete the control file if it exists.
	controlSocketPath := s.getControlSocketPath()
	if len(controlSocketPath) > 0 {
		if err := os.Remove(controlSocketPath); err != nil {
			log.Warningf("failed to delete control socket file %q: %v", controlSocketPath, err)
		}
	}
	pid := s.Pid.Load()
	if pid != 0 {
		if running, _ := s.IsRunning(); running {
			if err := s.switchCPULimit(cpuPhaseApp, cpuPhaseLifecycle); err != nil {
				log.Warningf("[Lifecycle CPU] Sandbox destruction will run under the application CPU limit: %v. This slows down gVisor teardown.", err)
			}
		}
		log.Debugf("Killing sandbox %q", s.ID)
		if err := specutils.KillProcess(pid, s.PidIdentity); err != nil {
			return fmt.Errorf("killing sandbox %q: %w", s.ID, err)
		}
		if err := s.waitForStopped(); err != nil {
			return fmt.Errorf("waiting sandbox %q stop: %w", s.ID, err)
		}
	}

	return nil
}

// SignalContainer sends the signal to a container in the sandbox. If all is
// true and signal is SIGKILL, then waits for all processes to exit before
// returning.
func (s *Sandbox) SignalContainer(cid string, sig unix.Signal, all bool) error {
	log.Debugf("Signal sandbox %q", s.ID)
	if sig == unix.SIGKILL && s.IsRootContainer(cid) {
		// This stops the application.
		if err := s.switchCPULimit(cpuPhaseApp, cpuPhaseLifecycle); err != nil {
			log.Warningf("[Lifecycle CPU] Sandbox teardown after SIGKILL of the root container will run under the application CPU limit: %v. This slows down gVisor teardown.", err)
		}
	}
	mode := sentryapi.DeliverToProcess
	if all {
		mode = sentryapi.DeliverToAllProcesses
	}

	args := sentryapi.SignalArgs{
		CID:   cid,
		Signo: int32(sig),
		Mode:  mode,
	}
	if err := s.call(sentryapi.ContMgrSignal, &args, nil); err != nil {
		return fmt.Errorf("signaling container %q: %w", cid, err)
	}
	return nil
}

// SignalProcess sends the signal to a particular process in the container. If
// fgProcess is true, then the signal is sent to the foreground process group
// in the same session that PID belongs to. This is only valid if the process
// is attached to a host TTY.
func (s *Sandbox) SignalProcess(cid string, pid int32, sig unix.Signal, fgProcess bool) error {
	log.Debugf("Signal sandbox %q", s.ID)

	mode := sentryapi.DeliverToProcess
	if fgProcess {
		mode = sentryapi.DeliverToForegroundProcessGroup
	}

	args := sentryapi.SignalArgs{
		CID:   cid,
		Signo: int32(sig),
		PID:   pid,
		Mode:  mode,
	}
	if err := s.call(sentryapi.ContMgrSignal, &args, nil); err != nil {
		return fmt.Errorf("signaling container %q PID %d: %v", cid, pid, err)
	}
	return nil
}

// SignalProcessGroup sends the signal to all processes in the process group
// identified by pgid. pgid is relative to the root PID namespace.
func (s *Sandbox) SignalProcessGroup(cid string, pgid int32, sig unix.Signal) error {
	log.Debugf("Signal sandbox %q process group %d", s.ID, pgid)

	args := sentryapi.SignalArgs{
		CID:   cid,
		Signo: int32(sig),
		PID:   pgid,
		Mode:  sentryapi.DeliverToProcessGroup,
	}
	if err := s.call(sentryapi.ContMgrSignal, &args, nil); err != nil {
		return fmt.Errorf("signaling container %q PGID %d: %v", cid, pgid, err)
	}
	return nil
}

// CheckpointOpts contains the options for checkpointing a sandbox.
type CheckpointOpts struct {
	Compression               statefile.CompressionLevel
	Resume                    bool
	Direct                    bool
	ExcludeCommittedZeroPages bool
	CudaCheckpointPath        string
	CudaCheckpointSequential  bool

	// Save/restore exec options.
	SaveRestoreExecArgv        string
	SaveRestoreExecTimeout     time.Duration
	SaveRestoreExecContainerID string
	SplitFSCheckpointPaths     []string
}

// Checkpoint sends the checkpoint call for a container in the sandbox.
// The statefile will be written to f.
func (s *Sandbox) Checkpoint(conf *config.Config, cid string, imagePath string, opts CheckpointOpts) error {
	log.Debugf("Checkpoint sandbox %q, imagePath %q, opts %+v", s.ID, imagePath, opts)

	bundles, err := fscheckpoint.ParseBundlesWithDefaultPrefix(opts.SplitFSCheckpointPaths, checkpointfiles.FSCheckpointDir)
	if err != nil {
		return fmt.Errorf("parsing filesystem checkpoint paths: %w", err)
	}
	if len(bundles) > 0 {
		// Verify we are not using GCS/gofer.
		gcsOptsPath := filepath.Join(imagePath, checkpointGCSOptsFileName)
		if _, err := os.Stat(gcsOptsPath); err == nil {
			return fmt.Errorf("split filesystem checkpoint is not supported with GCS/gofer")
		}
	}

	opt := controlapi.SaveOpts{
		Metadata:                       opts.Compression.ToMetadata(),
		AppMFExcludeCommittedZeroPages: opts.ExcludeCommittedZeroPages,
		Resume:                         opts.Resume,
		CudaCheckpointPath:             opts.CudaCheckpointPath,
		CudaCheckpointSequential:       opts.CudaCheckpointSequential,
		SplitFSCheckpointPaths:         bundles,
		ExecOpts: controlapi.SaveRestoreExecOpts{
			Argv:        opts.SaveRestoreExecArgv,
			Timeout:     opts.SaveRestoreExecTimeout,
			ContainerID: opts.SaveRestoreExecContainerID,
		},
	}
	defer opt.FilePayload.Close()
	if err := s.setCheckpointOptsFiles(conf, imagePath, opts, bundles, &opt); err != nil {
		return err
	}

	if err := s.switchCPULimit(cpuPhaseApp, cpuPhaseLifecycle); err != nil {
		log.Warningf("[Lifecycle CPU] Checkpoint will run under the application CPU limit: %v. This slows down gVisor checkpointing speed.", err)
	}
	if err := s.call(sentryapi.ContMgrCheckpoint, &opt, nil); err != nil {
		// The application may still be running.
		if err := s.applyAppCPULimit(cpuPhaseLifecycle); err != nil {
			log.Warningf("[Lifecycle CPU] Cannot restore the application CPU limit after failed checkpoint: %v", err)
		}
		if opt.UseCheckpointGofer {
			if target := getGCSURIFromImagePath(imagePath); target != "" {
				return fmt.Errorf("checkpointing container %q to %s: %w", cid, target, err)
			}
		}
		return fmt.Errorf("checkpointing container %q: %w", cid, err)
	}
	s.Checkpointed = true
	if opts.Resume {
		return s.applyAppCPULimit(cpuPhaseLifecycle)
	}
	return nil
}

// CheckpointBranch writes one TimeTravelContainer branch using the ordinary
// gVisor statefile format. This path is invoked only for durable checkpoints;
// Sandbox.ForkBranch remains entirely in memory.
func (s *Sandbox) CheckpointBranch(conf *config.Config, cid, branchID, imagePath string, opts CheckpointOpts) error {
	log.Debugf("Checkpoint sandbox %q branch %q, imagePath %q, opts %+v", s.ID, branchID, imagePath, opts)

	saveOpts := controlapi.SaveOpts{
		Metadata:                       opts.Compression.ToMetadata(),
		AppMFExcludeCommittedZeroPages: opts.ExcludeCommittedZeroPages,
		Resume:                         opts.Resume,
		ExecOpts: controlapi.SaveRestoreExecOpts{
			Argv:        opts.SaveRestoreExecArgv,
			Timeout:     opts.SaveRestoreExecTimeout,
			ContainerID: opts.SaveRestoreExecContainerID,
		},
	}
	defer func() {
		for _, file := range saveOpts.FilePayload.Files {
			_ = file.Close()
		}
	}()
	if err := s.setCheckpointOptsFiles(conf, imagePath, opts, nil /* bundles */, &saveOpts); err != nil {
		return err
	}
	args := boot.BranchCheckpointArgs{SaveOpts: saveOpts, BranchID: branchID}
	if err := s.call(boot.ContMgrCheckpointBranch, &args, nil); err != nil {
		return fmt.Errorf("checkpointing container %q branch %q: %w", cid, branchID, err)
	}
	return nil
}

func (s *Sandbox) setCheckpointOptsFiles(conf *config.Config, imagePath string, opts CheckpointOpts, bundles []fscheckpoint.Bundle, opt *controlapi.SaveOpts) error {
	clientSockFile, err := s.maybeStartCheckpointGoferAndGetSocket(conf, s.CgroupJSON.Cgroup, imagePath, "-allow-checkpoint-writes")
	if err != nil {
		return err
	}
	if clientSockFile == nil {
		return setCheckpointOptsFilesForLocalCheckpoint(conf, imagePath, opts, bundles, opt)
	}
	log.Infof("Saving to GCS via checkpoint gofer")
	opt.FilePayload.Files = append(opt.FilePayload.Files, clientSockFile)
	opt.UseCheckpointGofer = true
	opt.HavePagesFile = opts.Compression == statefile.CompressionLevelNone
	return nil
}

func setCheckpointOptsFilesForLocalCheckpoint(conf *config.Config, imagePath string, opts CheckpointOpts, bundles []fscheckpoint.Bundle, opt *controlapi.SaveOpts) error {
	files, err := createSaveFiles(imagePath, opts.Direct, opts.Compression)
	if err != nil {
		return err
	}
	opt.FilePayload.Files = files
	opt.HavePagesFile = len(files) > 1

	if len(bundles) > 0 {
		cleanLocalFiles := cleanup.Make(func() {
			for _, f := range files {
				_ = f.Close()
				_ = os.Remove(f.Name())
			}
		})
		defer cleanLocalFiles.Clean()

		fsFiles, err := createFSCheckpointBundlesLocalFiles(imagePath, bundles, opts.Direct)
		if err != nil {
			return fmt.Errorf("creating fs checkpoint files: %w", err)
		}
		opt.FilePayload.Files = append(opt.FilePayload.Files, fsFiles...)
		cleanLocalFiles.Release()
	}

	return nil
}

// createSaveFiles creates the files used by checkpoint to save the state. They are returned in
// the following order: sentry state, page metadata, page file. This is the same order expected by
// RPCs and argument passing to the sandbox.
func createSaveFiles(path string, direct bool, compression statefile.CompressionLevel) ([]*os.File, error) {
	var files []*os.File
	clean := cleanup.Make(func() {
		for _, f := range files {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	})
	defer clean.Clean()

	stateFilePath := filepath.Join(path, checkpointfiles.StateFileName)
	f, err := os.OpenFile(stateFilePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("creating checkpoint state file %q: %w", stateFilePath, err)
	}
	files = append(files, f)

	// When there is no compression, MemoryFile contents are page-aligned.
	// It is beneficial to store them separately so certain optimizations can be
	// applied during restore. See Restore().
	if compression == statefile.CompressionLevelNone {
		pagesMetadataFilePath := filepath.Join(path, checkpointfiles.PagesMetadataFileName)
		f, err = os.OpenFile(pagesMetadataFilePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
		if err != nil {
			return nil, fmt.Errorf("creating checkpoint pages metadata file %q: %w", pagesMetadataFilePath, err)
		}
		files = append(files, f)

		pagesFilePath := filepath.Join(path, checkpointfiles.PagesFileName)
		pagesWriteFlags := os.O_CREATE | os.O_EXCL | os.O_RDWR
		if direct {
			// The writes will be page-aligned, so it can be opened with O_DIRECT.
			pagesWriteFlags |= directIOFlag()
		}
		f, err := os.OpenFile(pagesFilePath, pagesWriteFlags, 0644)
		if err != nil {
			return nil, fmt.Errorf("creating checkpoint pages file %q: %w", pagesFilePath, err)
		}
		files = append(files, f)
	}

	clean.Release()
	return files, nil
}

// HasFSCheckpointManifest returns true if dir contains any filesystem
// checkpoint manifest (fscheckpoint.pb, <prefix>_fscheckpoint.pb, or
// <prefix>/fscheckpoint.pb).
func HasFSCheckpointManifest(dir string) bool {
	prefixes, err := discoverFSCheckpointPrefixes(dir)
	return err == nil && len(prefixes) > 0
}

func discoverFSCheckpointPrefixes(dir string) ([]string, error) {
	if dir == "" {
		return nil, nil
	}
	var prefixes []string
	suffix := "_" + checkpointfiles.FSCheckpointManifestFileName
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p != "." && d != nil && d.IsDir() {
				log.Warningf("Skipping unreadable directory %q while looking for filesystem checkpoint bundles: %v", filepath.Join(dir, p), err)
				return fs.SkipDir
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == checkpointfiles.FSCheckpointManifestFileName {
			prefixes = append(prefixes, strings.TrimSuffix(p, name))
		} else if pfx, ok := strings.CutSuffix(name, suffix); ok && pfx != "" {
			prefixes = append(prefixes, strings.TrimSuffix(p, suffix))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return prefixes, nil
}

func hasGCSOpts(imagePath string) bool {
	_, err := os.Stat(filepath.Join(imagePath, checkpointGCSOptsFileName))
	return err == nil
}

// isGCSRestorePath checks whether p refers to a GCS checkpoint directory
// directly (isPrefixed=false) or to a <gcsdir>/<prefix> bundle path inside a
// GCS checkpoint directory (isPrefixed=true).
func isGCSRestorePath(p string) (isGCS bool, isPrefixed bool) {
	p = filepath.Clean(p)
	fi, err := os.Stat(p)
	if err == nil && fi.IsDir() {
		return hasGCSOpts(p), false
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, false
	}
	// <prefix> may span multiple path components (e.g. "bundles/fs") whose
	// directories don't exist locally for a GCS checkpoint, so check the
	// closest existing ancestor of p.
	dir := filepath.Dir(p)
	for {
		fi, err := os.Stat(dir)
		if err == nil {
			return fi.IsDir() && hasGCSOpts(dir), true
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			return false, true
		}
		dir = parent
	}
}

func (s *Sandbox) openFSRestoreFiles(conf *config.Config, imagePaths []string, direct bool, cmd *exec.Cmd) ([]*os.File, error) {
	for _, p := range imagePaths {
		if isGCS, isPrefixed := isGCSRestorePath(p); isGCS && (isPrefixed || len(imagePaths) > 1) {
			return nil, fmt.Errorf("multi-bundle or prefixed filesystem checkpoint restore (%q) is not supported with GCS checkpoint gofer", p)
		}
	}
	if len(imagePaths) == 1 {
		clientSockFile, err := s.maybeStartCheckpointGoferAndGetSocket(conf, s.CgroupJSON.Cgroup, imagePaths[0], "-allow-fscheckpoint-reads")
		if err != nil {
			return nil, err
		}
		if clientSockFile != nil {
			cmd.Args = append(cmd.Args, "-fs-restore-checkpoint-gofer")
			log.Infof("Restoring filesystem checkpoint from GCS via checkpoint gofer")
			return []*os.File{clientSockFile}, nil
		}
	}
	return openFSRestoreFilesForLocalCheckpoint(imagePaths, direct)
}

func openFSRestoreFilesForLocalCheckpoint(imagePaths []string, direct bool) ([]*os.File, error) {
	var allFiles []*os.File
	closeCleanup := cleanup.Make(func() {
		for _, f := range allFiles {
			_ = f.Close()
		}
	})
	defer closeCleanup.Clean()

	seenBundles := make(map[string]struct{})
	addBundle := func(dir, pfx string) error {
		manifestPath := filepath.Clean(filepath.Join(dir, checkpointfiles.PrefixFileName(pfx, checkpointfiles.FSCheckpointManifestFileName)))
		if _, exists := seenBundles[manifestPath]; exists {
			return fmt.Errorf("duplicate filesystem checkpoint bundle (dir=%q, prefix=%q) in --fs-restore-image-path", filepath.Clean(dir), pfx)
		}
		seenBundles[manifestPath] = struct{}{}
		files, err := openFSRestoreBundleFiles(dir, pfx, direct)
		if err != nil {
			return err
		}
		allFiles = append(allFiles, files...)
		return nil
	}

	for _, part := range imagePaths {
		if part == "" {
			continue
		}
		hasTrailingSlash := strings.HasSuffix(part, "/")
		part = filepath.Clean(part)
		fi, err := os.Stat(part)
		if err == nil {
			if !fi.IsDir() {
				return nil, fmt.Errorf("fs restore image path %q is a file, expected a directory or <dir>/<prefix>", part)
			}
			prefixes, err := discoverFSCheckpointPrefixes(part)
			if err != nil {
				return nil, fmt.Errorf("reading fs restore directory %q: %w", part, err)
			}
			if len(prefixes) == 0 {
				prefixes = []string{""}
			}
			for _, pfx := range prefixes {
				if err := addBundle(part, pfx); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("stat fs restore image path %q: %w", part, err)
		}
		if hasTrailingSlash {
			return nil, fmt.Errorf("fs restore image directory %q does not exist: %w", part, err)
		}
		if err := addBundle(filepath.Dir(part), filepath.Base(part)); err != nil {
			return nil, err
		}
	}
	if len(allFiles) == 0 {
		return nil, fmt.Errorf("empty --fs-restore-image-path")
	}
	closeCleanup.Release()
	return allFiles, nil
}

// openFSRestoreBundleFiles opens the files of the filesystem checkpoint with
// the given prefix in imagePath for a restore, through openRestoreDir.
func openFSRestoreBundleFiles(imagePath, prefix string, direct bool) ([]*os.File, error) {
	dirFD, err := openRestoreDir(imagePath)
	if err != nil {
		return nil, fmt.Errorf("opening fs checkpoint directory %q failed: %w", imagePath, err)
	}
	defer unix.Close(dirFD)
	return openFSCheckpointLocalFiles(dirFD, imagePath, prefix, unix.O_RDONLY, direct)
}

// FSSaveOpts holds options to FSSave.
type FSSaveOpts struct {
	// If Direct is true, open checkpoint files with O_DIRECT where possible.
	Direct bool

	// If ExitAfterSaving is true, all sandboxed processes immediately exit
	// with status 0 after filesystem checkpoint saving, whether or not saving
	// is successful. This is equivalent to !CheckpointOpts.Resume, and is
	// provided for parity with that feature.
	ExitAfterSaving bool

	// Paths is the list of [<prefix>=][<container>:]<path> specifications to
	// save. Both prefixed (e.g., "rootfs=/", "fs=/data") and
	// unprefixed (e.g., "/", "all-tmpfs", "c1:/data") formats are supported.
	Paths []string
}

// FSSave sends the filesystem checkpointing call to the sandbox.
func (s *Sandbox) FSSave(conf *config.Config, cid string, imagePath string, opts FSSaveOpts) error {
	log.Debugf("Checkpoint filesystem for sandbox %q, imagePath %q, opts %+v", s.ID, imagePath, opts)

	bundles, err := fscheckpoint.ParseBundles(opts.Paths)
	if err != nil {
		return fmt.Errorf("parsing filesystem checkpoint paths: %w", err)
	}
	if len(bundles) == 0 {
		bundles = []fscheckpoint.Bundle{{}}
	}

	args := sentryapi.FSSaveArgs{
		ExitAfterSaving: opts.ExitAfterSaving,
		Paths:           bundles,
	}
	defer args.FilePayload.Close()
	if err := s.setFSSaveArgs(conf, imagePath, opts.Direct, bundles, &args); err != nil {
		return err
	}

	if err := s.call(sentryapi.ContMgrFSSave, &args, nil); err != nil {
		if args.UseCheckpointGofer {
			if target := getGCSURIFromImagePath(imagePath); target != "" {
				return fmt.Errorf("checkpointing filesystem for container %q to %s: %w", cid, target, err)
			}
		}
		return fmt.Errorf("checkpointing filesystem for container %q: %w", cid, err)
	}
	return nil
}

func (s *Sandbox) setFSSaveArgs(conf *config.Config, imagePath string, direct bool, bundles []fscheckpoint.Bundle, args *sentryapi.FSSaveArgs) error {
	// TODO(b/541219576): Support multi-bundle or prefixed filesystem checkpoint with GCS/gofer.
	if fscheckpoint.HasPrefixes(bundles) && hasGCSOpts(imagePath) {
		return fmt.Errorf("multi-bundle or prefixed filesystem checkpoint is not supported with GCS/gofer")
	}
	clientSockFile, err := s.maybeStartCheckpointGoferAndGetSocket(conf, s.CgroupJSON.Cgroup, imagePath, "-allow-fscheckpoint-writes")
	if err != nil {
		return err
	}
	if clientSockFile == nil {
		return setFSSaveArgsForLocalCheckpointFiles(conf, imagePath, direct, bundles, args)
	}
	log.Infof("Saving filesystem checkpoint to GCS via checkpoint gofer")
	args.FilePayload.Files = append(args.FilePayload.Files, clientSockFile)
	args.UseCheckpointGofer = true
	return nil
}

func setFSSaveArgsForLocalCheckpointFiles(conf *config.Config, imagePath string, direct bool, bundles []fscheckpoint.Bundle, args *sentryapi.FSSaveArgs) error {
	files, err := createFSCheckpointBundlesLocalFiles(imagePath, bundles, direct)
	if err != nil {
		return err
	}
	args.FilePayload.Files = files
	return nil
}

// createFSCheckpointBundlesLocalFiles creates the files of the given
// filesystem checkpoint bundles in imagePath, 4 files per bundle in bundle
// order.
func createFSCheckpointBundlesLocalFiles(imagePath string, bundles []fscheckpoint.Bundle, direct bool) ([]*os.File, error) {
	var allFiles []*os.File
	cleanLocalFiles := cleanup.Make(func() {
		for _, f := range allFiles {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	})
	defer cleanLocalFiles.Clean()

	for _, b := range bundles {
		files, err := createFSCheckpointLocalFiles(imagePath, b.Prefix, direct)
		if err != nil {
			return nil, err
		}
		allFiles = append(allFiles, files...)
	}
	cleanLocalFiles.Release()
	return allFiles, nil
}

// createFSCheckpointLocalFiles creates the files of the filesystem checkpoint
// with the given prefix in imagePath.
func createFSCheckpointLocalFiles(imagePath, prefix string, direct bool) ([]*os.File, error) {
	if strings.Contains(prefix, "/") {
		subDir := filepath.Dir(filepath.Join(imagePath, checkpointfiles.PrefixFileName(prefix, checkpointfiles.FSCheckpointManifestFileName)))
		if err := os.MkdirAll(subDir, 0755); err != nil {
			return nil, fmt.Errorf("creating fs checkpoint directory %q: %w", subDir, err)
		}
	}
	dirFD, err := unix.Open(imagePath, pathOnlyFlag|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening fs checkpoint directory %q failed: %w", imagePath, err)
	}
	defer unix.Close(dirFD)
	return openFSCheckpointLocalFiles(dirFD, imagePath, prefix, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, direct)
}

// openFSCheckpointLocalFiles opens the files of the filesystem checkpoint
// with the given prefix in imagePath, relative to dirFD, an FD for imagePath.
func openFSCheckpointLocalFiles(dirFD int, imagePath, prefix string, openFlags int, direct bool) ([]*os.File, error) {
	var files [4]*os.File
	closeCleanup := cleanup.Make(func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
				if openFlags&unix.O_CREAT != 0 {
					_ = os.Remove(f.Name())
				}
			}
		}
	})
	defer closeCleanup.Clean()

	// Use of O_DIRECT ~requires that I/O operations are aligned to some
	// unspecified [1] granularity that (as of this writing) is, in practice,
	// less than or equal to page size. Performance and memory pressure
	// benefits of O_DIRECT where applicable (avoiding page cache when it won't
	// be used) scale linearly with file size.
	// - Manifest file: no alignment guarantee, very small size
	// - Multi-tar files: no alignment guarantee, relatively small size
	// - Pages metadata file: no alignment guarantee, relatively small size
	// - Pages file: page-aligned I/O, relatively large size
	// Thus currently O_DIRECT is only used for pages file.
	//
	// [1] Obtainable via STATX_DIOALIGN / STATX_DIO_READ_ALIGN; "support
	// varies by filesystem". But we don't need to deal with this unless we
	// start having checkpoints stored on devices where the direct I/O size is
	// greater than page size.
	//
	// TODO: NOLINT - If multi-tar or pages metadata files get big, we can
	// guarantee alignment and enable async I/O by using
	// stateio.BufReader/Writer(stateio.FDReader/Writer) rather than
	// bufio.Reader/Writer(os.File) in the sentry.
	maybeODirect := 0
	if direct {
		maybeODirect = directIOFlag()
	}

	manifestFileName := checkpointfiles.PrefixFileName(prefix, checkpointfiles.FSCheckpointManifestFileName)
	manifestFile, err := openCheckpointFile(dirFD, imagePath, manifestFileName, openFlags)
	if err != nil {
		return nil, fmt.Errorf("opening manifest file %q: %w", filepath.Join(imagePath, manifestFileName), err)
	}
	files[0] = manifestFile

	multiTarFileName := checkpointfiles.PrefixFileName(prefix, checkpointfiles.FSCheckpointMultiTarFileName)
	multiTarFile, err := openCheckpointFile(dirFD, imagePath, multiTarFileName, openFlags)
	if err != nil {
		return nil, fmt.Errorf("opening multi-tar file %q: %w", filepath.Join(imagePath, multiTarFileName), err)
	}
	files[1] = multiTarFile

	pagesMetadataFileName := checkpointfiles.PrefixFileName(prefix, checkpointfiles.PagesMetadataFileName)
	pagesMetadataFile, err := openCheckpointFile(dirFD, imagePath, pagesMetadataFileName, openFlags)
	if err != nil {
		return nil, fmt.Errorf("opening pages metadata file %q: %w", filepath.Join(imagePath, pagesMetadataFileName), err)
	}
	files[2] = pagesMetadataFile

	pagesFileName := checkpointfiles.PrefixFileName(prefix, checkpointfiles.PagesFileName)
	pagesFile, err := openCheckpointFile(dirFD, imagePath, pagesFileName, openFlags|maybeODirect)
	if err != nil {
		return nil, fmt.Errorf("opening pages file %q: %w", filepath.Join(imagePath, pagesFileName), err)
	}
	files[3] = pagesFile

	closeCleanup.Release()
	return files[:], nil
}

// getGCSURIFromImagePath returns the GCS URI (e.g. "gs://bucket" or "gs://bucket/prefix")
// specified in gcs_opts.json under imagePath, or empty string if not applicable.
func getGCSURIFromImagePath(imagePath string) string {
	gcsOptsPath := path.Join(imagePath, checkpointGCSOptsFileName)
	data, err := os.ReadFile(gcsOptsPath)
	if err != nil {
		return ""
	}
	var opts struct {
		Bucket       string `json:"bucket"`
		ObjectPrefix string `json:"object_prefix"`
	}
	if err := json.Unmarshal(data, &opts); err != nil || opts.Bucket == "" {
		return ""
	}
	if opts.ObjectPrefix != "" {
		return fmt.Sprintf("gs://%s/%s", opts.Bucket, strings.TrimPrefix(opts.ObjectPrefix, "/"))
	}
	return fmt.Sprintf("gs://%s", opts.Bucket)
}

// maybeStartCheckpointGoferAndGetSocket checks if use of a checkpoint gofer is
// specified by configuration files in imagePath. If so, it starts the
// checkpoint gofer and returns an os.File representing a socket connected to
// it. Otherwise, it returns nil.
func (s *Sandbox) maybeStartCheckpointGoferAndGetSocket(conf *config.Config, cg cgroup.Cgroup, imagePath string, extraFlags ...string) (*os.File, error) {
	gcsOptsPath := path.Join(imagePath, checkpointGCSOptsFileName)
	gcsOptsFile, err := os.Open(gcsOptsPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Warningf("Failed to open %q: %v", gcsOptsPath, err)
		}
		return nil, nil
	}
	defer gcsOptsFile.Close()
	// Pass /dev/null as the checkpoint gofer's standard streams to avoid
	// polluting this process' logs. The checkpoint gofer accepts flags like
	// -debug-log, which are plumbed through to it by passing conf.ToFlags()
	// below.
	devNullFile, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s: %w", os.DevNull, err)
	}
	defer devNullFile.Close()
	socketFDs, err := hostSocketPair()
	if err != nil {
		return nil, fmt.Errorf("failed to create checkpoint gofer socketpair: %w", err)
	}
	defer unix.Close(socketFDs[1])
	clientSockFile := os.NewFile(uintptr(socketFDs[0]), "checkpointgofer-socket")
	err = cgroup.RunInCgroup(cg, func(cloneIntoCgroupFD *os.File) error {
		argv := append([]string{"runsc-checkpointgofer"}, conf.ToFlags()...)
		extraFiles := []uintptr{devNullFile.Fd(), devNullFile.Fd(), devNullFile.Fd(), uintptr(socketFDs[1]), gcsOptsFile.Fd()}

		// Add log file FDs.
		if conf.LogFilename != "" {
			f, err := log.OpenFile(conf.LogFilename, os.O_WRONLY|os.O_CREATE|os.O_APPEND, &log.DefaultFileOpts{})
			if err != nil {
				return fmt.Errorf("opening log file: %w", err)
			}
			defer f.Close()
			extraFiles = append(extraFiles, f.Fd())
			argv = append(argv, fmt.Sprintf("--log-fd=%d", len(extraFiles)-1))
		}
		lfOpts := &specutils.LogFileOpts{
			SandboxID: s.ID,
			CID:       s.ID,
			Command:   "checkpointgofer",
			Timestamp: s.StartTime,
		}
		if conf.DebugLog != "" && specutils.IsDebugCommand(conf, "checkpointgofer") {
			f, err := specutils.OpenDebugLogFile(conf.DebugLog, lfOpts)
			if err != nil {
				return fmt.Errorf("opening debug log file: %w", err)
			}
			defer f.Close()
			extraFiles = append(extraFiles, f.Fd())
			argv = append(argv, fmt.Sprintf("--debug-log-fd=%d", len(extraFiles)-1))
		}

		argv = append(argv, "checkpointgofer", "-sock-fd=3", "-gcs-opts-fd=4")
		argv = append(argv, extraFlags...)
		// Don't forward GOMAXPROCS defaults that apply to this process (in
		// particular, containerd-shim-runsc-v1 passes GOMAXPROCS=2 in
		// v1.service.newCommand()).
		env := slices.DeleteFunc(os.Environ(), func(env string) bool { return strings.HasPrefix(env, "GOMAXPROCS=") })
		sysProcAttr := &unix.SysProcAttr{
			// Detach from this session, otherwise the subprocess will get
			// SIGHUP and SIGCONT when re-parented.
			Setsid: true,
		}
		setCloneIntoCgroup(sysProcAttr, cloneIntoCgroupFD)
		_, err := gvisorbinaries.CheckpointGofer.ForkExec(gvisorbinaries.Options{
			Argv:        argv,
			Envv:        env,
			Files:       extraFiles,
			SysProcAttr: sysProcAttr,
		})
		return err
	})
	if err != nil {
		clientSockFile.Close()
		return nil, fmt.Errorf("failed to start checkpoint gofer: %w", err)
	}
	return clientSockFile, nil
}

func (s *Sandbox) maybeConfigureSandboxProcessForWorkloadTriggerSave(conf *config.Config, args *Args, cmd *exec.Cmd, donations *donation.Agency) error {
	path, err := sentryapi.GetAnnotationCheckpointPath(conf, args.Spec)
	if err != nil {
		return err
	}
	if len(path) == 0 {
		// Annotation is empty or non-existent, nothing else to do.
		return nil
	}

	comp, err := sentryapi.GetAnnotationCheckpointCompression(args.Spec)
	if err != nil {
		return err
	}
	direct := sentryapi.GetAnnotationCheckpointDirect(args.Spec)

	clientSockFile, err := s.maybeStartCheckpointGoferAndGetSocket(conf, s.CgroupJSON.Cgroup, path, "-allow-checkpoint-writes")
	if err != nil {
		return err
	}
	if clientSockFile != nil {
		donations.DonateAndClose("save-fds", clientSockFile)
		cmd.Args = append(cmd.Args, "-save-checkpoint-gofer")
		log.Infof("Enabling workload-trigger saving to GCS via checkpoint gofer")
	} else {
		files, err := createSaveFiles(path, direct, comp)
		if err != nil {
			return fmt.Errorf("failed to create auto save files: %w", err)
		}
		donations.DonateAndClose("save-fds", files...)
	}

	return nil
}

func (s *Sandbox) maybeConfigureSandboxProcessForWorkloadTriggerFSSave(conf *config.Config, args *Args, cmd *exec.Cmd, donations *donation.Agency) error {
	path := sentryapi.GetAnnotationFSCheckpointPath(args.Spec)
	if len(path) == 0 {
		return nil
	}
	bundles, err := fscheckpoint.ParseBundles(sentryapi.GetAnnotationFSCheckpointPaths(args.Spec))
	if err != nil {
		return fmt.Errorf("parsing dev.gvisor.internal.fscheckpoint.paths annotation: %w", err)
	}
	if len(bundles) == 0 {
		bundles = []fscheckpoint.Bundle{{}}
	}
	// TODO(b/541219576): Support multi-bundle or prefixed filesystem checkpoint with GCS/gofer.
	if fscheckpoint.HasPrefixes(bundles) && hasGCSOpts(path) {
		return fmt.Errorf("multi-bundle or prefixed filesystem checkpoint is not supported with GCS/gofer")
	}

	clientSockFile, err := s.maybeStartCheckpointGoferAndGetSocket(conf, s.CgroupJSON.Cgroup, path, "-allow-fscheckpoint-writes")
	if err != nil {
		return err
	}
	if clientSockFile != nil {
		donations.DonateAndClose("fs-save-fds", clientSockFile)
		cmd.Args = append(cmd.Args, "-fs-save-checkpoint-gofer")
		log.Infof("Enabling workload-trigger filesystem checkpoint saving to GCS via checkpoint gofer")
	} else {
		files, err := createFSCheckpointBundlesLocalFiles(path, bundles, sentryapi.GetAnnotationFSCheckpointDirect(args.Spec))
		if err != nil {
			return fmt.Errorf("failed to create auto fs save files: %w", err)
		}
		donations.DonateAndClose("fs-save-fds", files...)
	}

	return nil
}

// Pause sends the pause call for a container in the sandbox.
func (s *Sandbox) Pause(cid string) error {
	log.Debugf("Pause sandbox %q", s.ID)
	if err := s.call(sentryapi.ContMgrPause, nil, nil); err != nil {
		return fmt.Errorf("pausing container %q: %w", cid, err)
	}
	return nil
}

// Resume sends the resume call for a container in the sandbox.
func (s *Sandbox) Resume(cid string) error {
	log.Debugf("Resume sandbox %q", s.ID)
	if err := s.call(sentryapi.ContMgrResume, nil, nil); err != nil {
		return fmt.Errorf("resuming container %q: %w", cid, err)
	}
	return nil
}

// ForkBranch creates an in-memory branch in the sandbox family.
func (s *Sandbox) ForkBranch(args *boot.ForkBranchArgs) (boot.BranchInfo, error) {
	var info boot.BranchInfo
	if err := s.call(boot.ContMgrForkBranch, args, &info); err != nil {
		return boot.BranchInfo{}, fmt.Errorf("forking live branch %q: %w", args.ID, err)
	}
	return info, nil
}

// ForkBranches creates sibling in-memory branches in one sandbox-family
// operation.
func (s *Sandbox) ForkBranches(args *boot.ForkBranchesArgs) ([]boot.BranchInfo, error) {
	var infos []boot.BranchInfo
	if err := s.call(boot.ContMgrForkBranches, args, &infos); err != nil {
		return nil, fmt.Errorf("forking %d live branches: %w", len(args.IDs), err)
	}
	return infos, nil
}

// CaptureDistributedFork starts a remote-memory snapshot in the Sentry.
func (s *Sandbox) CaptureDistributedFork(args *boot.DistributedForkCaptureArgs) (boot.DistributedForkSessionInfo, error) {
	var info boot.DistributedForkSessionInfo
	if err := s.call(boot.ContMgrCaptureDistributedFork, args, &info); err != nil {
		return boot.DistributedForkSessionInfo{}, fmt.Errorf("capturing distributed fork %q: %w", args.SessionID, err)
	}
	return info, nil
}

// CaptureDistributedForkMany starts sibling remote-memory snapshots in one
// Sentry pause.
func (s *Sandbox) CaptureDistributedForkMany(args *boot.DistributedForkCaptureManyArgs) ([]boot.DistributedForkSessionInfo, error) {
	var infos []boot.DistributedForkSessionInfo
	if err := s.call(boot.ContMgrCaptureDistributedForkMany, args, &infos); err != nil {
		return nil, fmt.Errorf("capturing %d distributed forks: %w", len(args.Children), err)
	}
	return infos, nil
}

// ServeDistributedForkConnection donates one host-accepted TCP stream.
func (s *Sandbox) ServeDistributedForkConnection(args *boot.DistributedForkServeArgs) error {
	if err := s.call(boot.ContMgrServeDistributedForkConnection, args, nil); err != nil {
		return fmt.Errorf("serving distributed fork session %q: %w", args.SessionID, err)
	}
	return nil
}

// ServeDistributedFilesystemConnection donates one accepted TTC filesystem
// stream to the Sentry that owns the source repository and any upstream
// resolvers needed for multihop service.
func (s *Sandbox) ServeDistributedFilesystemConnection(args *boot.DistributedForkServeArgs) error {
	if err := s.call(boot.ContMgrServeDistributedFilesystemConnection, args, nil); err != nil {
		return fmt.Errorf("serving distributed filesystem session %q: %w", args.SessionID, err)
	}
	return nil
}

// ExportDistributedForkSnapshot persists a distributed session's page stream.
func (s *Sandbox) ExportDistributedForkSnapshot(args *boot.DistributedForkExportArgs) (*boot.DistributedForkExportInfo, error) {
	var info boot.DistributedForkExportInfo
	if err := s.call(boot.ContMgrExportDistributedForkSnapshot, args, &info); err != nil {
		return nil, fmt.Errorf("exporting distributed fork snapshot %q: %w", args.SessionID, err)
	}
	return &info, nil
}

// DistributedForkDependencyStatus reports target-side remote-memory progress.
func (s *Sandbox) DistributedForkDependencyStatus(branchID string) (pgalloc.AsyncPagesFileLoadStats, error) {
	var status pgalloc.AsyncPagesFileLoadStats
	err := s.call(boot.ContMgrDistributedForkDependencyStatus, &boot.DistributedForkDependencyArgs{BranchID: branchID}, &status)
	if err != nil {
		return pgalloc.AsyncPagesFileLoadStats{}, fmt.Errorf("reading distributed fork dependency for branch %q: %w", branchID, err)
	}
	return status, nil
}

// PageLoadStatus reports all target-side asynchronous page readers, including
// readers whose backing is durable and has no source-node dependency.
func (s *Sandbox) PageLoadStatus(branchID string) (pgalloc.AsyncPagesFileLoadStats, error) {
	var status pgalloc.AsyncPagesFileLoadStats
	err := s.call(boot.ContMgrDistributedForkDependencyStatus, &boot.DistributedForkDependencyArgs{BranchID: branchID, IncludeDurable: true}, &status)
	if err != nil {
		return pgalloc.AsyncPagesFileLoadStats{}, fmt.Errorf("reading page-load status for branch %q: %w", branchID, err)
	}
	return status, nil
}

// ReclaimImageChunks frees the rehydrated chunks of the family's memory that
// no branch uses any more, and returns every chunk freed so, in hexadecimal.
func (s *Sandbox) ReclaimImageChunks(branchID string) ([]string, error) {
	var objects []string
	if err := s.call(boot.ContMgrReclaimImageChunks, &boot.DistributedForkDependencyArgs{BranchID: branchID}, &objects); err != nil {
		return nil, fmt.Errorf("reclaiming unused image chunks of branch %q: %w", branchID, err)
	}
	return objects, nil
}

// SetDistributedForkPrefetchWindow changes future target remote-memory reads.
func (s *Sandbox) SetDistributedForkPrefetchWindow(branchID string, behind, ahead uint64) error {
	args := &boot.DistributedForkDependencyArgs{BranchID: branchID, PrefetchBehindBytes: behind, PrefetchBytes: ahead}
	if err := s.call(boot.ContMgrSetDistributedForkPrefetchWindow, args, nil); err != nil {
		return fmt.Errorf("setting distributed fork prefetch window for branch %q: %w", branchID, err)
	}
	return nil
}

// DrainDistributedForkMemory eagerly loads all remote pages for one branch.
func (s *Sandbox) DrainDistributedForkMemory(branchID string) error {
	if err := s.call(boot.ContMgrDrainDistributedForkMemory, &boot.DistributedForkDependencyArgs{BranchID: branchID}, nil); err != nil {
		return fmt.Errorf("draining distributed fork memory for branch %q: %w", branchID, err)
	}
	return nil
}

// DrainDistributedForkFilesystems eagerly loads remote filesystem objects
// without changing sparse-memory residency.
func (s *Sandbox) DrainDistributedForkFilesystems(branchID string) error {
	if err := s.call(boot.ContMgrDrainDistributedForkFilesystems, &boot.DistributedForkDependencyArgs{BranchID: branchID}, nil); err != nil {
		return fmt.Errorf("draining distributed fork filesystems for branch %q: %w", branchID, err)
	}
	return nil
}

// DistributedForkFilesystemDrainStatus reports asynchronous filesystem
// materialization progress.
func (s *Sandbox) DistributedForkFilesystemDrainStatus(branchID string) (boot.DistributedForkFilesystemDrainStatus, error) {
	var status boot.DistributedForkFilesystemDrainStatus
	if err := s.call(boot.ContMgrDistributedForkFilesystemDrainStatus, &boot.DistributedForkDependencyArgs{BranchID: branchID}, &status); err != nil {
		return boot.DistributedForkFilesystemDrainStatus{}, fmt.Errorf("reading distributed filesystem drain status for branch %q: %w", branchID, err)
	}
	return status, nil
}

// HandoffDistributedForkMemory replaces a live source with a sparse manifest.
func (s *Sandbox) HandoffDistributedForkMemory(args *boot.DistributedForkHandoffArgs) error {
	if err := s.call(boot.ContMgrHandoffDistributedForkMemory, args, nil); err != nil {
		return fmt.Errorf("handing off distributed fork memory for branch %q: %w", args.BranchID, err)
	}
	return nil
}

// DistributedForkMemoryHandoffStatus reports asynchronous reader-switch progress.
func (s *Sandbox) DistributedForkMemoryHandoffStatus(branchID string) (boot.DistributedForkHandoffStatus, error) {
	var status boot.DistributedForkHandoffStatus
	if err := s.call(boot.ContMgrDistributedForkMemoryHandoffStatus, &boot.BranchArgs{ID: branchID}, &status); err != nil {
		return boot.DistributedForkHandoffStatus{}, fmt.Errorf("reading distributed graph handoff for branch %q: %w", branchID, err)
	}
	return status, nil
}

// DistributedForkSessionStatus returns remote-memory transfer progress.
func (s *Sandbox) DistributedForkSessionStatus(id string) (boot.DistributedForkSessionStatus, error) {
	var status boot.DistributedForkSessionStatus
	if err := s.call(boot.ContMgrDistributedForkSessionStatus, &boot.DistributedForkSessionArgs{SessionID: id}, &status); err != nil {
		return boot.DistributedForkSessionStatus{}, fmt.Errorf("reading distributed fork session %q: %w", id, err)
	}
	return status, nil
}

// CancelDistributedForkSession releases a remote-memory snapshot.
func (s *Sandbox) CancelDistributedForkSession(id string) error {
	if err := s.call(boot.ContMgrCancelDistributedForkSession, &boot.DistributedForkSessionArgs{SessionID: id}, nil); err != nil {
		return fmt.Errorf("canceling distributed fork session %q: %w", id, err)
	}
	return nil
}

// CompleteDistributedForkSession releases drained source memory ownership.
func (s *Sandbox) CompleteDistributedForkSession(id string) error {
	if err := s.call(boot.ContMgrCompleteDistributedForkSession, &boot.DistributedForkSessionArgs{SessionID: id}, nil); err != nil {
		return fmt.Errorf("completing distributed fork session %q: %w", id, err)
	}
	return nil
}

// AbortDistributedForkImport closes the streams with which a remote fork's
// import reads its lost source.
func (s *Sandbox) AbortDistributedForkImport(id string) error {
	if err := s.call(boot.ContMgrAbortDistributedForkImport, &boot.DistributedForkSessionArgs{SessionID: id}, nil); err != nil {
		return fmt.Errorf("aborting distributed fork import %q: %w", id, err)
	}
	return nil
}

// RestoreDistributedFork installs a hidden, paused remote target Kernel.
func (s *Sandbox) RestoreDistributedFork(args *boot.DistributedForkRestoreArgs) (boot.DistributedForkRestoreInfo, error) {
	var info boot.DistributedForkRestoreInfo
	if err := s.call(boot.ContMgrRestoreDistributedFork, args, &info); err != nil {
		return boot.DistributedForkRestoreInfo{}, fmt.Errorf("restoring distributed fork %q: %w", args.SessionID, err)
	}
	return info, nil
}

// RestoreDurableDehydration installs a process-independent local branch image.
func (s *Sandbox) RestoreDurableDehydration(args *boot.DurableDehydrationRestoreArgs) (boot.DurableDehydrationRestoreInfo, error) {
	var info boot.DurableDehydrationRestoreInfo
	if err := s.call(boot.ContMgrRestoreDurableDehydration, args, &info); err != nil {
		return boot.DurableDehydrationRestoreInfo{}, fmt.Errorf("restoring durable dehydration branch %q: %w", args.ID, err)
	}
	return info, nil
}

// ListBranches lists all in-memory branches in the sandbox family.
func (s *Sandbox) ListBranches() ([]boot.BranchInfo, error) {
	var branches []boot.BranchInfo
	if err := s.call(boot.ContMgrListBranches, nil, &branches); err != nil {
		return nil, fmt.Errorf("listing live branches: %w", err)
	}
	return branches, nil
}

// ListBranchesWithoutMetrics is ListBranches without what forks of the
// branches measured, which most of a listing is, unless the Sentry is of a
// build that gives it still.
func (s *Sandbox) ListBranchesWithoutMetrics() ([]boot.BranchInfo, error) {
	var branches []boot.BranchInfo
	if err := s.call(boot.ContMgrListBranches, &boot.ListBranchesArgs{WithoutMetrics: true}, &branches); err != nil {
		return nil, fmt.Errorf("listing live branches: %w", err)
	}
	return branches, nil
}

// PauseBranch pauses one in-memory branch.
func (s *Sandbox) PauseBranch(id string) error {
	if err := s.call(boot.ContMgrPauseBranch, &boot.BranchArgs{ID: id}, nil); err != nil {
		return fmt.Errorf("pausing live branch %q: %w", id, err)
	}
	return nil
}

// RenameBranch changes one branch's visible name.
func (s *Sandbox) RenameBranch(id, newID string) error {
	if err := s.call(boot.ContMgrRenameBranch, &boot.BranchRenameArgs{ID: id, NewID: newID}, nil); err != nil {
		return fmt.Errorf("renaming live branch %q to %q: %w", id, newID, err)
	}
	return nil
}

// ResumeBranch resumes one in-memory branch.
func (s *Sandbox) ResumeBranch(id string) error {
	if err := s.call(boot.ContMgrResumeBranch, &boot.BranchArgs{ID: id}, nil); err != nil {
		return fmt.Errorf("resuming live branch %q: %w", id, err)
	}
	return nil
}

// SnapshotFilesystemBranch snapshots one persistent resource in a branch.
func (s *Sandbox) SnapshotFilesystemBranch(args *boot.FilesystemBranchSnapshotArgs) error {
	if err := s.call(boot.ContMgrSnapshotFilesystemBranch, args, nil); err != nil {
		return fmt.Errorf("snapshotting filesystem resource %q from branch %q: %w", args.ResourceID, args.BranchID, err)
	}
	return nil
}

// CollectFilesystemGarbage has the sandbox collect what no branch of its TTC
// volumes reaches any longer.
func (s *Sandbox) CollectFilesystemGarbage() error {
	if err := s.call(boot.ContMgrCollectFilesystemGarbage, &boot.CollectFilesystemGarbageArgs{}, nil); err != nil {
		return fmt.Errorf("collecting TTC filesystem garbage: %w", err)
	}
	return nil
}

// CollectReleasedFilesystemGarbage has the sandbox collect what the branches
// it destroyed with DestroyBranchAndRelease held. A sandbox of a build
// without it runs a full collection.
func (s *Sandbox) CollectReleasedFilesystemGarbage() error {
	if err := s.call(boot.ContMgrCollectFilesystemGarbage, &boot.CollectFilesystemGarbageArgs{Released: true}, nil); err != nil {
		return fmt.Errorf("collecting released TTC filesystem garbage: %w", err)
	}
	return nil
}

// ReclaimStoppedBranchFilesystem has the sandbox remove filesystem branch
// branch, of a branch that it no longer runs, from its TTC volumes.
func (s *Sandbox) ReclaimStoppedBranchFilesystem(branch string) error {
	if err := s.call(boot.ContMgrReclaimStoppedBranchFilesystem, &boot.FilesystemBranchArgs{FilesystemBranch: branch}, nil); err != nil {
		return fmt.Errorf("reclaiming TTC filesystem branch %q: %w", branch, err)
	}
	return nil
}

// PublishBranchFilesystemMetadata publishes completed TTC filesystem metadata
// for manager-side observations such as diff and resource accounting.
func (s *Sandbox) PublishBranchFilesystemMetadata(id string) error {
	if err := s.call(boot.ContMgrPublishBranchFilesystemMetadata, &boot.BranchArgs{ID: id}, nil); err != nil {
		return fmt.Errorf("publishing filesystem metadata for branch %q: %w", id, err)
	}
	return nil
}

// PublishBranchesFilesystemMetadata is PublishBranchFilesystemMetadata of each
// of ids, in one call. A Sentry of a build without the call, which a newer
// ttcd may run beside, publishes them one by one, over one connection.
func (s *Sandbox) PublishBranchesFilesystemMetadata(ids []string) error {
	conn, err := s.sandboxConnect()
	if err != nil {
		return err
	}
	defer conn.Close()
	err = conn.Call(boot.ContMgrPublishBranchesFilesystemMetadata, &boot.BranchesArgs{IDs: ids}, nil)
	var remote urpc.RemoteError
	if !errors.As(err, &remote) || remote.Message != urpc.ErrUnknownMethod.Error() {
		if err != nil {
			return fmt.Errorf("publishing filesystem metadata for branches %q: %w", ids, err)
		}
		return nil
	}
	for _, id := range ids {
		if err := conn.Call(boot.ContMgrPublishBranchFilesystemMetadata, &boot.BranchArgs{ID: id}, nil); err != nil {
			return fmt.Errorf("publishing filesystem metadata for branch %q: %w", id, err)
		}
	}
	return nil
}

// SetBranchQuarantine changes one branch's external-connectivity bit.
func (s *Sandbox) SetBranchQuarantine(id string, enabled bool) error {
	args := boot.BranchQuarantineArgs{ID: id, Enabled: enabled}
	if err := s.call(boot.ContMgrSetBranchQuarantine, &args, nil); err != nil {
		return fmt.Errorf("setting branch %q quarantine to %t: %w", id, enabled, err)
	}
	return nil
}

// DehydrateBranch hibernates one branch.
func (s *Sandbox) DehydrateBranch(id string, metadataFile *os.File) (*boot.BranchDehydrateInfo, error) {
	args := &boot.BranchDehydrateArgs{ID: id}
	if metadataFile != nil {
		args.FilePayload.Files = []*os.File{metadataFile}
	}
	var info boot.BranchDehydrateInfo
	if err := s.call(boot.ContMgrDehydrateBranch, args, &info); err != nil {
		return nil, fmt.Errorf("dehydrating branch %q: %w", id, err)
	}
	return &info, nil
}

// ExportDehydratedBranch streams one graph-native immutable memory capture.
func (s *Sandbox) ExportDehydratedBranch(args *boot.BranchDehydrationExportArgs) (*boot.BranchDehydrationExportInfo, error) {
	var info boot.BranchDehydrationExportInfo
	if err := s.call(boot.ContMgrExportDehydratedBranch, args, &info); err != nil {
		return nil, fmt.Errorf("exporting dehydrated branch %q: %w", args.ID, err)
	}
	return &info, nil
}

// RehydrateBranch reconstructs one dehydrated branch.
func (s *Sandbox) RehydrateBranch(id string) error {
	if err := s.call(boot.ContMgrRehydrateBranch, &boot.BranchArgs{ID: id}, nil); err != nil {
		return fmt.Errorf("rehydrating branch %q: %w", id, err)
	}
	return nil
}

// DestroyBranch destroys one in-memory branch.
func (s *Sandbox) DestroyBranch(id string) error {
	if err := s.call(boot.ContMgrDestroyBranch, &boot.BranchArgs{ID: id}, nil); err != nil {
		return fmt.Errorf("destroying live branch %q: %w", id, err)
	}
	return nil
}

// DestroyBranchAndReclaim destroys one in-memory branch and releases its
// persistent filesystem roots after its Kernel references are gone.
func (s *Sandbox) DestroyBranchAndReclaim(id string) error {
	if err := s.call(boot.ContMgrDestroyBranchAndReclaim, &boot.DestroyBranchArgs{BranchArgs: boot.BranchArgs{ID: id}}, nil); err != nil {
		return fmt.Errorf("destroying and reclaiming live branch %q: %w", id, err)
	}
	return nil
}

// DestroyBranchAndRelease is DestroyBranchAndReclaim, but leaves what only the
// branch's filesystems held to CollectReleasedFilesystemGarbage, which
// collects once for several such removals. A sandbox of a build without it
// collects at once.
func (s *Sandbox) DestroyBranchAndRelease(id string) error {
	if err := s.call(boot.ContMgrDestroyBranchAndReclaim, &boot.DestroyBranchArgs{BranchArgs: boot.BranchArgs{ID: id}, Release: true}, nil); err != nil {
		return fmt.Errorf("destroying and releasing live branch %q: %w", id, err)
	}
	return nil
}

// PrepareStopBranch moves process-local Loader bookkeeping away from a branch
// before its init process is terminated.
func (s *Sandbox) PrepareStopBranch(id string) error {
	if err := s.call(boot.ContMgrPrepareStopBranch, &boot.BranchArgs{ID: id}, nil); err != nil {
		return fmt.Errorf("preparing live branch %q for stop: %w", id, err)
	}
	return nil
}

// BranchProcesses lists processes in one in-memory branch.
func (s *Sandbox) BranchProcesses(branchID, cid string) ([]*controlapi.Process, error) {
	args := &boot.BranchProcessesArgs{BranchID: branchID, CID: cid}
	var processes []*controlapi.Process
	if err := s.call(boot.ContMgrBranchProcesses, args, &processes); err != nil {
		return nil, fmt.Errorf("listing processes in live branch %q: %w", branchID, err)
	}
	return processes, nil
}

// BranchesProcesses is BranchProcesses of each of branchIDs, in one call: the
// processes of each, or, in errs, why they could not be listed. err is the
// call's own failure. A Sentry of a build without the call, which a newer
// ttcd may run beside, lists them one by one, over one connection.
func (s *Sandbox) BranchesProcesses(branchIDs []string, cid string) (processes [][]*controlapi.Process, errs []error, err error) {
	conn, err := s.sandboxConnect()
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	processes = make([][]*controlapi.Process, len(branchIDs))
	errs = make([]error, len(branchIDs))
	var results []boot.BranchProcessesResult
	err = conn.Call(boot.ContMgrBranchesProcesses, &boot.BranchesProcessesArgs{BranchIDs: branchIDs, CID: cid}, &results)
	if remote := (urpc.RemoteError{}); errors.As(err, &remote) && remote.Message == urpc.ErrUnknownMethod.Error() {
		for i, id := range branchIDs {
			if err := conn.Call(boot.ContMgrBranchProcesses, &boot.BranchProcessesArgs{BranchID: id, CID: cid}, &processes[i]); err != nil {
				errs[i] = fmt.Errorf("listing processes in live branch %q: %w", id, err)
			}
		}
		return processes, errs, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("listing processes in live branches: %w", err)
	}
	if len(results) != len(branchIDs) {
		return nil, nil, fmt.Errorf("listing processes in %d live branches listed %d", len(branchIDs), len(results))
	}
	for i, result := range results {
		if result.Error != "" {
			errs[i] = fmt.Errorf("listing processes in live branch %q: %w", branchIDs[i], urpc.RemoteError{Message: result.Error})
			continue
		}
		processes[i] = result.Processes
	}
	return processes, errs, nil
}

// BranchRootfsSize gets logical writable rootfs usage in one branch.
func (s *Sandbox) BranchRootfsSize(branchID, cid string) (controlapi.RootfsSize, error) {
	args := &boot.BranchRootfsSizeArgs{BranchID: branchID, CID: cid}
	var size controlapi.RootfsSize
	if err := s.call(boot.ContMgrBranchRootfsSize, args, &size); err != nil {
		return controlapi.RootfsSize{}, fmt.Errorf("getting rootfs size in live branch %q: %w", branchID, err)
	}
	return size, nil
}

// FamilyResidentMemory accounts mapped resident guest pages in this Sentry,
// and their versions' bitmaps if versions is true (see
// boot.FamilyResidentMemoryArgs).
func (s *Sandbox) FamilyResidentMemory(versions bool) (boot.FamilyResidentMemory, error) {
	var memory boot.FamilyResidentMemory
	if err := s.call(boot.ContMgrFamilyResidentMemory, &boot.FamilyResidentMemoryArgs{Versions: versions}, &memory); err != nil {
		return boot.FamilyResidentMemory{}, fmt.Errorf("accounting family resident memory: %w", err)
	}
	return memory, nil
}

// SignalBranch sends a signal within one in-memory branch.
func (s *Sandbox) SignalBranch(args *boot.BranchSignalArgs) error {
	if err := s.call(boot.ContMgrBranchSignal, args, nil); err != nil {
		return fmt.Errorf("signaling live branch %q: %w", args.BranchID, err)
	}
	return nil
}

// WaitBranch waits for a process in one in-memory branch.
func (s *Sandbox) WaitBranch(args *boot.BranchWaitArgs) (uint32, error) {
	var waitStatus uint32
	if err := s.call(boot.ContMgrBranchWait, args, &waitStatus); err != nil {
		return 0, fmt.Errorf("waiting in live branch %q: %w", args.BranchID, err)
	}
	return waitStatus, nil
}

// ExecSessions lists managed exec sessions in one in-memory branch.
func (s *Sandbox) ExecSessions(args *boot.ExecSessionsArgs) ([]boot.ExecSessionInfo, error) {
	var sessions []boot.ExecSessionInfo
	if err := s.call(boot.ContMgrExecSessions, args, &sessions); err != nil {
		return nil, fmt.Errorf("listing exec sessions in live branch %q: %w", args.BranchID, err)
	}
	return sessions, nil
}

// BranchesExecSessions is ExecSessions of each of branchIDs, in one call: the
// sessions of each, or, in errs, why they could not be listed. err is the
// call's own failure. A Sentry of a build without the call, which a newer
// ttcd may run beside, lists them one by one, over one connection.
func (s *Sandbox) BranchesExecSessions(branchIDs []string, cid string) (sessions [][]boot.ExecSessionInfo, errs []error, err error) {
	conn, err := s.sandboxConnect()
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	sessions = make([][]boot.ExecSessionInfo, len(branchIDs))
	errs = make([]error, len(branchIDs))
	var results []boot.BranchExecSessionsResult
	err = conn.Call(boot.ContMgrBranchesExecSessions, &boot.BranchesExecSessionsArgs{BranchIDs: branchIDs, CID: cid}, &results)
	if remote := (urpc.RemoteError{}); errors.As(err, &remote) && remote.Message == urpc.ErrUnknownMethod.Error() {
		for i, id := range branchIDs {
			if err := conn.Call(boot.ContMgrExecSessions, &boot.ExecSessionsArgs{BranchID: id, CID: cid}, &sessions[i]); err != nil {
				errs[i] = fmt.Errorf("listing exec sessions in live branch %q: %w", id, err)
			}
		}
		return sessions, errs, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("listing exec sessions in live branches: %w", err)
	}
	if len(results) != len(branchIDs) {
		return nil, nil, fmt.Errorf("listing exec sessions in %d live branches listed %d", len(branchIDs), len(results))
	}
	for i, result := range results {
		if result.Error != "" {
			errs[i] = fmt.Errorf("listing exec sessions in live branch %q: %w", branchIDs[i], urpc.RemoteError{Message: result.Error})
			continue
		}
		sessions[i] = result.Sessions
	}
	return sessions, errs, nil
}

// WaitExecSession waits for a managed exec process by stable session ID.
func (s *Sandbox) WaitExecSession(args *boot.ExecSessionArgs) (uint32, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("creating exec wait liveness pipe: %w", err)
	}
	defer reader.Close()
	defer writer.Close()
	waitArgs := &boot.ExecWaitArgs{
		FilePayload:     urpc.FilePayload{Files: []*os.File{reader}},
		ExecSessionArgs: *args,
	}
	var waitStatus uint32
	if err := s.call(boot.ContMgrExecWait, waitArgs, &waitStatus); err != nil {
		return 0, fmt.Errorf("waiting for exec session %q in live branch %q: %w", args.ExecID, args.BranchID, err)
	}
	return waitStatus, nil
}

// SignalExecSession signals a managed exec process by stable session ID.
func (s *Sandbox) SignalExecSession(args *boot.ExecSessionArgs) error {
	if err := s.call(boot.ContMgrExecSignal, args, nil); err != nil {
		return fmt.Errorf("signaling exec session %q in live branch %q: %w", args.ExecID, args.BranchID, err)
	}
	return nil
}

// PushConsole has the Sentry push a process's console to the file args
// carries, in the background, once it holds the Kernel's lifetime.
func (s *Sandbox) PushConsole(args *boot.ConsolePushArgs) error {
	if err := s.call(boot.ContMgrConsolePush, args, nil); err != nil {
		return fmt.Errorf("pushing internal console %q of live branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return nil
}

// ConsoleOutput has the Sentry copy a branch-local internal console's stdout
// and stderr to the two files args passes, which it writes blocking, until
// both end, and returns then.
func (s *Sandbox) ConsoleOutput(args *boot.ConsoleOutputArgs) error {
	if err := s.call(boot.ContMgrConsoleOutput, args, nil); err != nil {
		return fmt.Errorf("copying output of internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return nil
}

// ConsoleInput has the Sentry copy the file args passes, which it reads
// blocking, into a branch-local internal console's stdin until it ends.
func (s *Sandbox) ConsoleInput(args *boot.ConsoleInputArgs) error {
	if err := s.call(boot.ContMgrConsoleInput, args, nil); err != nil {
		return fmt.Errorf("streaming input to internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return nil
}

// ReadConsole performs one nonblocking branch-local internal-console read.
func (s *Sandbox) ReadConsole(args *boot.ConsoleReadArgs) (boot.ConsoleReadResult, error) {
	var result boot.ConsoleReadResult
	if err := s.call(boot.ContMgrConsoleRead, args, &result); err != nil {
		return boot.ConsoleReadResult{}, fmt.Errorf("reading internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return result, nil
}

// ObserveConsole returns terminal state without consuming console streams.
func (s *Sandbox) ObserveConsole(args *boot.ConsoleObservationArgs) (kernel.InternalConsoleObservation, error) {
	var result kernel.InternalConsoleObservation
	if err := s.call(boot.ContMgrConsoleObservation, args, &result); err != nil {
		return kernel.InternalConsoleObservation{}, err
	}
	return result, nil
}

// WatchConsole copies newline-delimited, Sentry-driven terminal observations
// to output until the branch changes lifecycle, the client disconnects, or an
// error occurs. The long-lived uRPC replaces client-side observation polling.
func (s *Sandbox) WatchConsole(args *boot.ConsoleObservationArgs, output io.Writer) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("creating console watch pipe: %w", err)
	}
	copyDone := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(output, reader)
		_ = reader.Close()
		copyDone <- copyErr
	}()
	watchArgs := &boot.ConsoleWatchArgs{
		FilePayload:            urpc.FilePayload{Files: []*os.File{writer}},
		ConsoleObservationArgs: *args,
	}
	callErr := s.call(boot.ContMgrConsoleWatch, watchArgs, nil)
	_ = writer.Close()
	copyErr := <-copyDone
	if copyErr != nil {
		return fmt.Errorf("copying terminal observations: %w", copyErr)
	}
	if callErr != nil {
		return fmt.Errorf("watching internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, callErr)
	}
	return nil
}

// WaitConsole waits for branch-local internal-console I/O readiness.
func (s *Sandbox) WaitConsole(args *boot.ConsoleWaitArgs) (boot.ConsoleWaitResult, error) {
	var result boot.ConsoleWaitResult
	if err := s.call(boot.ContMgrConsoleWait, args, &result); err != nil {
		return boot.ConsoleWaitResult{}, fmt.Errorf("waiting for internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return result, nil
}

// WriteConsole performs one nonblocking branch-local internal-console write.
func (s *Sandbox) WriteConsole(args *boot.ConsoleWriteArgs) (boot.ConsoleWriteResult, error) {
	var result boot.ConsoleWriteResult
	if err := s.call(boot.ContMgrConsoleWrite, args, &result); err != nil {
		return boot.ConsoleWriteResult{}, fmt.Errorf("writing internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return result, nil
}

// CloseConsoleStdin closes a branch-local internal console's input stream.
func (s *Sandbox) CloseConsoleStdin(args *boot.ConsoleCloseStdinArgs) error {
	if err := s.call(boot.ContMgrConsoleCloseStdin, args, nil); err != nil {
		return fmt.Errorf("closing internal console %q stdin in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return nil
}

// ResizeConsole changes a branch-local PTY console's window size.
func (s *Sandbox) ResizeConsole(args *boot.ConsoleResizeArgs) error {
	if err := s.call(boot.ContMgrConsoleResize, args, nil); err != nil {
		return fmt.Errorf("resizing internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return nil
}

// RemoveConsole unregisters a transient branch-local internal console.
func (s *Sandbox) RemoveConsole(args *boot.ConsoleRemoveArgs) error {
	if err := s.call(boot.ContMgrConsoleRemove, args, nil); err != nil {
		return fmt.Errorf("removing internal console %q in branch %q: %w", args.ConsoleID, args.BranchID, err)
	}
	return nil
}

// Usage sends the collect call for a container in the sandbox.
func (s *Sandbox) Usage(Full bool) (controlapi.MemoryUsage, error) {
	log.Debugf("Usage sandbox %q", s.ID)
	opts := controlapi.MemoryUsageOpts{Full: Full}
	var m controlapi.MemoryUsage
	if err := s.call(sentryapi.UsageCollect, &opts, &m); err != nil {
		return controlapi.MemoryUsage{}, fmt.Errorf("collecting usage: %w", err)
	}
	return m, nil
}

// UsageFD sends the usagefd call for a container in the sandbox.
func (s *Sandbox) UsageFD() (*controlapi.MemoryUsageRecord, error) {
	log.Debugf("Usage sandbox %q", s.ID)
	opts := controlapi.MemoryUsageFileOpts{Version: 1}
	var m controlapi.MemoryUsageFile
	if err := s.call(sentryapi.UsageUsageFD, &opts, &m); err != nil {
		return nil, fmt.Errorf("collecting usage FD: %w", err)
	}

	if len(m.FilePayload.Files) != 2 {
		return nil, fmt.Errorf("wants exactly two fds")
	}
	return controlapi.NewMemoryUsageRecord(*m.FilePayload.Files[0], *m.FilePayload.Files[1])
}

// fetchRegisteredMetrics starts fetching the metrics registered in the
// sandbox, if it exports metrics.
// Must be called before untrusted code starts running in the sandbox.
func (s *Sandbox) fetchRegisteredMetrics() func() (*metricpb.MetricRegistration, error) {
	if s.MetricServerAddress == "" {
		return func() (*metricpb.MetricRegistration, error) { return nil, nil } // No-op
	}
	log.Debugf("Getting metric registration information from sandbox %q", s.ID)
	var registeredMetrics controlapi.MetricsRegistrationResponse
	done := make(chan error, 1)
	go func() { done <- s.call(sentryapi.MetricsGetRegistered, nil, &registeredMetrics) }()
	return func() (*metricpb.MetricRegistration, error) {
		if err := <-done; err != nil {
			return nil, fmt.Errorf("cannot get registered metrics: %w", err)
		}
		return registeredMetrics.RegisteredMetrics, nil
	}
}

// TimeSaved returns the cached CPU and wall time saved by restoration.
//
// +checklocksexclude:s.savingsMu
func (s *Sandbox) TimeSaved() (cpu, wall time.Duration) {
	s.savingsMu.Lock()
	defer s.savingsMu.Unlock()
	return s.CPUTimeSaved, s.WallTimeSaved
}

// ExportMetrics returns a snapshot of metric values from the sandbox in Prometheus format.
//
// +checklocksexclude:s.savingsMu
func (s *Sandbox) ExportMetrics(opts controlapi.MetricsExportOpts) (*prometheus.Snapshot, error) {
	log.Debugf("Metrics export sandbox %q", s.ID)

	// Update time saved metrics before exporting, if not exported already for
	// restored sandboxes.
	if s.Restored {
		cpu, wall := s.TimeSaved()
		if cpu == 0 && wall == 0 {
			var savings sentryapi.Savings
			if err := s.call(sentryapi.ContMgrGetSavings, nil, &savings); err != nil {
				log.Warningf("Failed to get time saved metrics")
			} else {
				// Do not hold savingsMu across the RPC: another export may
				// time out and still need to read the cached pair. Publish
				// only if a concurrent export has not already populated it.
				s.savingsMu.Lock()
				if s.CPUTimeSaved == 0 && s.WallTimeSaved == 0 {
					s.CPUTimeSaved = savings.CPUTimeSaved
					s.WallTimeSaved = savings.WallTimeSaved
				}
				s.savingsMu.Unlock()
			}
		}
	}

	var data controlapi.MetricsExportData
	if err := s.call(sentryapi.MetricsExport, &opts, &data); err != nil {
		return nil, err
	}
	// Since we do not trust the output of the sandbox as-is, double-check that the options were
	// respected.
	if err := opts.Verify(&data); err != nil {
		return nil, err
	}
	return data.Snapshot, nil
}

// IsRunning returns true if the sandbox process is running (and not a zombie).
func (s *Sandbox) IsRunning() (bool, error) {
	return specutils.IsProcessRunning(s.Pid.Load(), s.PidIdentity)
}

// Stacks collects and returns all stacks for the sandbox.
func (s *Sandbox) Stacks() (string, error) {
	log.Debugf("Stacks sandbox %q", s.ID)
	var stacks string
	if err := s.call(sentryapi.DebugStacks, nil, &stacks); err != nil {
		return "", fmt.Errorf("getting sandbox %q stacks: %w", s.ID, err)
	}
	return stacks, nil
}

// HeapProfile writes a heap profile to the given file.
func (s *Sandbox) HeapProfile(f *os.File, delay time.Duration) error {
	if delay > 0 {
		log.Infof("Delaying heap profile collection for %v", delay)
	}
	log.Debugf("Heap profile %q", s.ID)
	opts := controlapi.HeapProfileOpts{
		FilePayload: urpc.FilePayload{Files: []*os.File{f}},
		Delay:       delay,
	}
	return s.call(sentryapi.ProfileHeap, &opts, nil)
}

// GoroutineProfile writes a goroutine stack dump to the given file.
func (s *Sandbox) GoroutineProfile(f *os.File) error {
	log.Debugf("Goroutine profile %q", s.ID)
	opts := controlapi.GoroutineProfileOpts{
		FilePayload: urpc.FilePayload{Files: []*os.File{f}},
	}
	return s.call(sentryapi.ProfileGoroutine, &opts, nil)
}

// CPUProfile collects a CPU profile.
func (s *Sandbox) CPUProfile(f *os.File, duration time.Duration) error {
	log.Debugf("CPU profile %q", s.ID)
	opts := controlapi.CPUProfileOpts{
		FilePayload: urpc.FilePayload{Files: []*os.File{f}},
		Duration:    duration,
	}
	return s.call(sentryapi.ProfileCPU, &opts, nil)
}

// BlockProfile writes a block profile to the given file.
func (s *Sandbox) BlockProfile(f *os.File, duration time.Duration) error {
	log.Debugf("Block profile %q", s.ID)
	opts := controlapi.BlockProfileOpts{
		FilePayload: urpc.FilePayload{Files: []*os.File{f}},
		Duration:    duration,
	}
	return s.call(sentryapi.ProfileBlock, &opts, nil)
}

// MutexProfile writes a mutex profile to the given file.
func (s *Sandbox) MutexProfile(f *os.File, duration time.Duration) error {
	log.Debugf("Mutex profile %q", s.ID)
	opts := controlapi.MutexProfileOpts{
		FilePayload: urpc.FilePayload{Files: []*os.File{f}},
		Duration:    duration,
	}
	return s.call(sentryapi.ProfileMutex, &opts, nil)
}

// Trace collects an execution trace.
func (s *Sandbox) Trace(f *os.File, duration time.Duration) error {
	log.Debugf("Trace %q", s.ID)
	opts := controlapi.TraceProfileOpts{
		FilePayload: urpc.FilePayload{Files: []*os.File{f}},
		Duration:    duration,
	}
	return s.call(sentryapi.ProfileTrace, &opts, nil)
}

// ChangeLogging changes logging options.
func (s *Sandbox) ChangeLogging(args controlapi.LoggingArgs) error {
	log.Debugf("Change logging start %q", s.ID)
	if err := s.call(sentryapi.LoggingChange, &args, nil); err != nil {
		return fmt.Errorf("changing sandbox %q logging: %w", s.ID, err)
	}
	return nil
}

// DestroyContainer destroys the given container. If it is the root container,
// then the entire sandbox is destroyed.
func (s *Sandbox) DestroyContainer(cid string) error {
	if err := s.destroyContainer(cid); err != nil {
		// If the sandbox isn't running, the container has already been destroyed,
		// ignore the error in this case.
		running, runErr := s.IsRunning()
		if runErr != nil {
			return fmt.Errorf("checking if sandbox is running after destroy error (%v): %w", err, runErr)
		}
		if running {
			return err
		}
	}
	return nil
}

func (s *Sandbox) destroyContainer(cid string) error {
	if s.IsRootContainer(cid) {
		log.Debugf("Destroying root container by destroying sandbox, cid: %s", cid)
		return s.destroy()
	}

	log.Debugf("Destroying container, cid: %s, sandbox: %s", cid, s.ID)
	if err := s.call(sentryapi.ContMgrDestroySubcontainer, &cid, nil); err != nil {
		return fmt.Errorf("destroying container %q: %w", cid, err)
	}
	return nil
}

// waitForStopped waits for the sandbox to actually stop.
// This should only be called when the sandbox is known to be shutting down.
func (s *Sandbox) waitForStopped() error {
	const waitTimeout = 2 * time.Minute
	if s.child {
		s.statusMu.Lock()
		defer s.statusMu.Unlock()
		pid := s.Pid.Load()
		if pid == 0 {
			return nil
		}
		// The sandbox process is a child of the current process,
		// so we can wait on it to terminate and collect its zombie.
		if _, err := unix.Wait4(int(pid), &s.status, 0, nil); err != nil {
			return fmt.Errorf("error waiting the sandbox process: %v", err)
		}
		s.Pid.Store(0)
		return nil
	}
	pid := s.Pid.Load()
	if pid == 0 {
		return nil
	}
	return specutils.WaitForNonChildExit(pid, s.PidIdentity, waitTimeout)
}

// configureStdios change stdios ownership to give access to the sandbox
// process. This may be skipped depending on the configuration.
func (s *Sandbox) configureStdios(conf *config.Config, stdios []*os.File) error {
	if conf.Rootless || conf.AllowRunAsCurrentUserWithoutChroot() {
		// Cannot change ownership without CAP_CHOWN.
		return nil
	}

	if s.UID < 0 || s.GID < 0 {
		panic(fmt.Sprintf("sandbox UID/GID is not set: %d/%d", s.UID, s.GID))
	}
	for _, file := range stdios {
		log.Debugf("Changing %q ownership to %d/%d", file.Name(), s.UID, s.GID)
		if err := file.Chown(s.UID, s.GID); err != nil {
			if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EROFS) {
				log.Warningf("can't change an owner of %s: %s", file.Name(), err)
				continue
			}
			return err
		}
	}
	return nil
}

// deviceFileForPlatform opens the device file for the given platform. If the
// platform does not need a device file, then nil is returned.
// devicePath may be empty to use a sane platform-specific default.
func deviceFileForPlatform(name, devicePath string) (*fd.FD, error) {
	p, err := platformdesc.Lookup(name)
	if err != nil {
		return nil, err
	}

	f, err := p.OpenDevice(devicePath)
	if err != nil {
		return nil, fmt.Errorf("opening device file for platform %q: %w", name, err)
	}
	return f, nil
}

// getNvproxyDriverVersion returns the NVIDIA driver ABI version to use by
// nvproxy, or "latest", which the sentry resolves to the newest supported ABI.
func getNvproxyDriverVersion(conf *config.Config) (string, error) {
	switch conf.NVProxyDriverVersion {
	case "":
		return nvconf.HostDriverVersion()
	case "latest":
		return conf.NVProxyDriverVersion, nil
	default:
		version, err := nvconf.DriverVersionFrom(conf.NVProxyDriverVersion)
		return version.String(), err
	}
}

// sentryBinary returns the Sentry sidecar binary that boots the sandbox.
func sentryBinary(conf *config.Config) *gvisorbinaries.Binary {
	if conf.Network == config.NetworkPlugin {
		return &gvisorbinaries.GvisorSentryPluginStack
	}
	return &gvisorbinaries.GvisorSentry
}

// ExitedBeforeStartError means that the sandbox exited before a container
// could be started in it (failed to boot).
func ExitedBeforeStartError(conf *config.Config) error {
	err := errors.New("the sandbox exited before the container started (see the sandbox logs)")
	if permsErr := checkBinaryPermissions(conf); permsErr != nil {
		return fmt.Errorf("%w: %v", err, permsErr)
	}
	return err
}

// checkBinaryPermissions verifies that the required binary bits are set on
// the Sentry executable, which re-executes itself as an unprivileged user.
func checkBinaryPermissions(conf *config.Config) error {
	// All platforms need the other exe bit
	neededBits := os.FileMode(0001)
	if conf.Platform == "ptrace" {
		// Ptrace needs the other read bit
		neededBits |= os.FileMode(0004)
	}

	exePath, err := sentryBinary(conf).Path()
	if err != nil {
		return fmt.Errorf("getting Sentry path: %v", err)
	}

	// Check the permissions of the Sentry binary and print an error if it
	// doesn't match expectations.
	info, err := os.Stat(exePath)
	if err != nil {
		return fmt.Errorf("stat file: %v", err)
	}

	if info.Mode().Perm()&neededBits != neededBits {
		return fmt.Errorf("%s", specutils.FaqErrorMsg("runsc-perms", fmt.Sprintf("%s does not have the correct permissions", exePath)))
	}
	return nil
}

// CgroupsReadControlFile reads a single cgroupfs control file in the sandbox.
func (s *Sandbox) CgroupsReadControlFile(file controlapi.CgroupControlFile) (string, error) {
	log.Debugf("CgroupsReadControlFiles sandbox %q", s.ID)
	args := controlapi.CgroupsReadArgs{
		Args: []controlapi.CgroupsReadArg{
			{
				File: file,
			},
		},
	}
	var out controlapi.CgroupsResults
	if err := s.call(sentryapi.CgroupsReadControlFiles, &args, &out); err != nil {
		return "", err
	}
	if len(out.Results) != 1 {
		return "", fmt.Errorf("expected 1 result, got %d, raw: %+v", len(out.Results), out)
	}
	return out.Results[0].Unpack()
}

// CgroupsWriteControlFile writes a single cgroupfs control file in the sandbox.
func (s *Sandbox) CgroupsWriteControlFile(file controlapi.CgroupControlFile, value string) error {
	log.Debugf("CgroupsReadControlFiles sandbox %q", s.ID)
	args := controlapi.CgroupsWriteArgs{
		Args: []controlapi.CgroupsWriteArg{
			{
				File:  file,
				Value: value,
			},
		},
	}
	var out controlapi.CgroupsResults
	if err := s.call(sentryapi.CgroupsWriteControlFiles, &args, &out); err != nil {
		return err
	}
	if len(out.Results) != 1 {
		return fmt.Errorf("expected 1 result, got %d, raw: %+v", len(out.Results), out)
	}
	return out.Results[0].AsError()
}

// fixPidns looks at the PID namespace path. If that path corresponds to the
// sandbox process PID namespace, then change the spec so that the container
// joins the sandbox root namespace.
func (s *Sandbox) fixPidns(spec *specs.Spec) {
	pidns, ok := specutils.GetNS(specs.PIDNamespace, spec)
	if !ok {
		// pidns was not set, nothing to fix.
		return
	}
	if pidns.Path != fmt.Sprintf("/proc/%d/ns/pid", s.Pid.Load()) {
		// Fix only if the PID namespace corresponds to the sandbox's.
		return
	}

	for i := range spec.Linux.Namespaces {
		if spec.Linux.Namespaces[i].Type == specs.PIDNamespace {
			// Removing the namespace makes the container join the sandbox root
			// namespace.
			log.Infof("Fixing PID namespace in spec from %q to make the container join the sandbox root namespace", pidns.Path)
			spec.Linux.Namespaces = append(spec.Linux.Namespaces[:i], spec.Linux.Namespaces[i+1:]...)
			return
		}
	}
	panic("unreachable")
}

// ConfigureCmdForRootless configures cmd to donate a socket FD that can be
// used to synchronize userns configuration.
func ConfigureCmdForRootless(cmd *exec.Cmd, donations *donation.Agency) (*os.File, error) {
	fds, err := hostSocketPair()
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fds[1]), "userns sync other FD")
	donations.DonateAndClose("sync-userns-fd", f)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &unix.SysProcAttr{}
	}
	if err := configureRootlessCommandCapabilities(cmd); err != nil {
		unix.Close(fds[0])
		unix.Close(fds[1])
		return nil, err
	}
	return os.NewFile(uintptr(fds[0]), "userns sync FD"), nil
}

// CanUseUnprivilegedMapping checks if the requested user namespace mappings
// can be applied manually without requiring setuid privileges (like newuidmap).
//
// The Linux kernel strictly requires that an unprivileged process writing to
// /proc/[pid]/uid_map or gid_map must map exactly one contiguous ID, and the
// mapped host ID must exactly match the process's effective UID/GID.
func CanUseUnprivilegedMapping(spec *specs.Spec) bool {
	if spec.Linux == nil {
		return true
	}
	if len(spec.Linux.UIDMappings) > 0 {
		if len(spec.Linux.UIDMappings) != 1 ||
			spec.Linux.UIDMappings[0].Size != 1 ||
			int(spec.Linux.UIDMappings[0].HostID) != unix.Geteuid() {
			return false
		}
	}
	if len(spec.Linux.GIDMappings) > 0 {
		if len(spec.Linux.GIDMappings) != 1 ||
			spec.Linux.GIDMappings[0].Size != 1 ||
			int(spec.Linux.GIDMappings[0].HostID) != unix.Getegid() {
			return false
		}
	}
	return true
}

// SetUserMappings uses newuidmap/newgidmap programs to set up user ID mappings
// for process pid.
func SetUserMappings(spec *specs.Spec, pid int) error {
	log.Debugf("Setting user mappings")
	if len(spec.Linux.UIDMappings) > 0 {
		args := []string{strconv.Itoa(pid)}
		for _, idMap := range spec.Linux.UIDMappings {
			log.Infof("Mapping host uid %d to container uid %d (size=%d)",
				idMap.HostID, idMap.ContainerID, idMap.Size)
			args = append(args,
				strconv.Itoa(int(idMap.ContainerID)),
				strconv.Itoa(int(idMap.HostID)),
				strconv.Itoa(int(idMap.Size)),
			)
		}

		out, err := exec.Command("newuidmap", args...).CombinedOutput()
		log.Debugf("newuidmap: %#v\n%s", args, out)
		if err != nil {
			return fmt.Errorf("newuidmap failed: %w", err)
		}
	}

	if len(spec.Linux.GIDMappings) > 0 {
		args := []string{strconv.Itoa(pid)}
		for _, idMap := range spec.Linux.GIDMappings {
			log.Infof("Mapping host uid %d to container uid %d (size=%d)",
				idMap.HostID, idMap.ContainerID, idMap.Size)
			args = append(args,
				strconv.Itoa(int(idMap.ContainerID)),
				strconv.Itoa(int(idMap.HostID)),
				strconv.Itoa(int(idMap.Size)),
			)
		}
		out, err := exec.Command("newgidmap", args...).CombinedOutput()
		log.Debugf("newgidmap: %#v\n%s", args, out)
		if err != nil {
			return fmt.Errorf("newgidmap failed: %w", err)
		}
	}
	return nil
}

// Mount mounts a filesystem in a container.
func (s *Sandbox) Mount(cid, fstype, src, dest string) error {
	var files []*os.File
	switch fstype {
	case "erofs":
		if imageFile, err := os.Open(src); err != nil {
			return fmt.Errorf("opening %s: %v", src, err)
		} else {
			files = append(files, imageFile)
		}

	default:
		return fmt.Errorf("unsupported filesystem type: %v", fstype)
	}

	args := sentryapi.MountArgs{
		ContainerID: cid,
		Source:      src,
		Destination: dest,
		FsType:      fstype,
		FilePayload: urpc.FilePayload{Files: files},
	}
	return s.call(sentryapi.ContMgrMount, &args, nil)
}

// ContainerRuntimeState returns the runtime state of a container.
func (s *Sandbox) ContainerRuntimeState(cid string) (sentryapi.ContainerRuntimeState, error) {
	log.Debugf("ContainerRuntimeState, sandbox: %q, cid: %q", s.ID, cid)
	var state sentryapi.ContainerRuntimeState
	if err := s.call(sentryapi.ContMgrContainerRuntimeState, &cid, &state); err != nil {
		return sentryapi.RuntimeStateInvalid, fmt.Errorf("getting container state (CID: %q): %w", cid, err)
	}
	log.Debugf("ContainerRuntimeState, sandbox: %q, cid: %q, state: %v", s.ID, cid, state)
	return state, nil
}

// TarRootfsUpperLayer serializes the rootfs upper layer of a given
// container to a tar file. When the rootfs is not an overlayfs, it
// returns an error. It writes the tar file to outFD.
func (s *Sandbox) TarRootfsUpperLayer(containerID string, outFD *os.File) error {
	log.Debugf("TarRootfsUpperLayer, sandbox: %q, container: %q", s.ID, containerID)
	opts := controlapi.TarRootfsUpperLayerOpts{
		ContainerID: containerID,
		FilePayload: urpc.FilePayload{Files: []*os.File{outFD}},
	}
	if err := s.call(sentryapi.FsTarRootfsUpperLayer, &opts, nil); err != nil {
		return fmt.Errorf("serializing rootfs upper layer to tar: %w", err)
	}
	return nil
}

// ReadFile reads a file of the sandbox from the given container (or root container if containerID is empty) up to the specified size from the specified offset.
func (s *Sandbox) ReadFile(containerID, path string, offset, size int64, outFD *os.File) error {
	log.Debugf("ReadFile, sandbox: %q, container: %q, path: %q, offset: %d, size: %d", s.ID, containerID, path, offset, size)
	opts := api.ReadOpts{
		ContainerID: containerID,
		Path:        path,
		Offset:      offset,
		Size:        size,
		FilePayload: urpc.FilePayload{Files: []*os.File{outFD}},
	}
	if err := s.call(sentryapi.FsRead, &opts, nil); err != nil {
		return fmt.Errorf("reading file %q: %w", path, err)
	}
	return nil
}

func setCloExeOnAllFDs() error {
	fdDir := hostFDDirectory()
	f, err := os.Open(fdDir)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", fdDir, err)

	}
	defer f.Close()
	for {
		dents, err := f.Readdirnames(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", fdDir, err)
		}
		for _, dent := range dents {
			fd, err := strconv.Atoi(dent)
			if err != nil {
				return fmt.Errorf("failed to convert %s entry %q to int: %w", fdDir, dent, err)
			}
			if fd == int(f.Fd()) {
				continue
			}
			flags, _, errno := unix.RawSyscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETFD, 0)
			if errno != 0 {
				if errno == unix.EBADF {
					// Raced with the FD being closed.
					continue
				}
				return fmt.Errorf("error getting descriptor flags: %w", errno)
			}
			if flags&unix.FD_CLOEXEC != 0 {
				continue
			}
			flags |= unix.FD_CLOEXEC
			if _, _, errno := unix.RawSyscall(unix.SYS_FCNTL, uintptr(fd), unix.F_SETFD, flags); errno != 0 {
				if errno == unix.EBADF {
					// Raced with the FD being closed.
					continue
				}
				return fmt.Errorf("error setting CLOEXEC: %w", errno)
			}
		}
	}
	return nil
}

var setCloseExecOnce sync.Once

// SetCloExeOnAllFDs sets CLOEXEC on every descriptor exposed by the host's
// descriptor directory. This avoids
// leaking inherited FDs from the parent (caller) to subprocesses created.
func SetCloExeOnAllFDs() (retErr error) {
	// Sufficient to do this only once per runsc invocation. Avoid double work.
	setCloseExecOnce.Do(func() { retErr = setCloExeOnAllFDs() })
	return
}

// GetNetworkConfig returns the network links and routes config applied during
// root container creation.
func (s *Sandbox) GetNetworkConfig() (*sentryapi.CreateLinksAndRoutesArgs, error) {
	log.Debugf("GetNetworkConfig, sandbox: %q", s.ID)
	var networkArgs sentryapi.CreateLinksAndRoutesArgs
	if err := s.call(sentryapi.ContMgrGetNetworkConfig, nil, &networkArgs); err != nil {
		return nil, fmt.Errorf("error getting network config (CID: %q): %w", s.ID, err)
	}
	return &networkArgs, nil
}

func rootfsUpperTarFlags(p string) int {
	flags := os.O_RDONLY
	if !specutils.IsProcFDPath(p) {
		flags |= unix.O_NOFOLLOW
	}
	return flags
}
