// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/container"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
)

type portIngressBinding struct {
	target   selector
	binding  ttcbundle.PortBinding
	listener net.Listener
	cancel   context.CancelFunc
}

type preparedRunIngress struct {
	target   selector
	bindings []ttcbundle.PortBinding
}

var errIngressPortNotFound = errors.New("ephemeral ingress port not found")

// portIngressManager owns node-local, intentionally ephemeral published
// ports. Each accepted connection resolves current authority placement, so the
// listening endpoint remains valid after migration without being recreated on
// the destination node.
type portIngressManager struct {
	router portIngressRouter
	mu     sync.Mutex
	ports  map[string]*portIngressBinding
}

// portIngressRouter separates the lifetime of a node-local listening socket
// from the runtime that currently owns its target. Compute daemons resolve the
// route through their authority catalog; outbound-only control daemons resolve it
// through a linearizable authority read. Keeping this boundary here prevents
// the command proxy from accidentally moving an ingress socket to the branch
// owner.
type portIngressRouter interface {
	Resolve(selector) (selector, error)
	ResolveFamily(string) (string, error)
	// Exists refuses a branch, as a command of a branch that does not exist
	// is refused, if it does not exist: in a cluster, if the authority has
	// no placement of it, whatever its state.
	Exists(selector) error
	// Forward connects a connection to a port of the guest of a target,
	// which it resolves as Resolve does, from the same reads of the
	// authority that route the connection.
	Forward(context.Context, selector, uint16, net.Conn) error
	Clustered() bool
}

type daemonPortIngressRouter struct{ server *daemonServer }

type controlOnlyPortIngressRouter struct {
	cluster *controlOnlyCluster
	root    string
}

func newPortIngressManager(server *daemonServer) *portIngressManager {
	return newRoutedPortIngressManager(daemonPortIngressRouter{server: server})
}

func newRoutedPortIngressManager(router portIngressRouter) *portIngressManager {
	return &portIngressManager{router: router, ports: make(map[string]*portIngressBinding)}
}

func ingressPortKey(binding ttcbundle.PortBinding) string {
	return net.JoinHostPort(binding.HostIP, strconv.Itoa(int(binding.HostPort))) + "/" + binding.Protocol
}

func (m *portIngressManager) Publish(target selector, binding ttcbundle.PortBinding) error {
	if binding.Protocol != "tcp" {
		return fmt.Errorf("unsupported published-port protocol %q", binding.Protocol)
	}
	if m == nil || m.router == nil {
		return errors.New("published-port ingress is unavailable")
	}
	resolved, err := m.router.Resolve(target)
	if err != nil {
		return err
	}
	return m.publishResolved(resolved, binding)
}

func (r daemonPortIngressRouter) Clustered() bool {
	return r.server != nil && r.server.clusterPlacements != nil
}

func (r daemonPortIngressRouter) Resolve(target selector) (selector, error) {
	resolved, _, _, err := r.resolve(target)
	return resolved, err
}

// resolve is Resolve, which in a cluster also returns the branch's placement,
// and what the authority said of the branch, which the branch's resolution on
// this node takes rather than reading it again: a connection is routed by one
// read of the authority, where it took four, 3.7 ms of each connection to a
// node that does not hold the authority.
func (r daemonPortIngressRouter) resolve(target selector) (selector, *cluster.PlacementRecord, *claimedBranchAuthority, error) {
	if r.server == nil {
		return selector{}, nil, nil, errors.New("published-port daemon is unavailable")
	}
	if r.server.clusterPlacements != nil {
		family, placement, claim, err := r.placementOf(target)
		if err != nil {
			return selector{}, nil, nil, err
		}
		if placement.State != cluster.PlacementRunning && placement.State != cluster.PlacementPaused {
			return selector{}, nil, nil, fmt.Errorf("branch %q is %s", target.branch, placement.State)
		}
		if placement.Quarantined {
			return selector{}, nil, nil, fmt.Errorf("branch %q is quarantined", target.branch)
		}
		if info, loadErr := r.serverStore().LoadContainer(family); loadErr == nil {
			if info.NetworkMode != "ttc" {
				return selector{}, nil, nil, fmt.Errorf("container %q uses network mode %q, not ttc", info.Name, info.NetworkMode)
			}
		} else if !errors.Is(loadErr, os.ErrNotExist) && r.server.dataRoot != "" {
			return selector{}, nil, nil, fmt.Errorf("loading published-port family metadata: %w", loadErr)
		}
		return selector{container: family, branch: target.branch}, placement, claim, nil
	}
	info, err := r.serverStore().LoadContainer(target.container)
	if err != nil {
		return selector{}, nil, nil, err
	}
	branch, err := persistentBranchInfo(info, target.branch)
	if err != nil {
		return selector{}, nil, nil, err
	}
	if branch.State != "running" && branch.State != "paused" {
		return selector{}, nil, nil, fmt.Errorf("branch %q is %s", target.branch, branch.State)
	}
	if branch.Quarantined {
		return selector{}, nil, nil, fmt.Errorf("branch %q is quarantined", target.branch)
	}
	if info.NetworkMode != "ttc" {
		return selector{}, nil, nil, fmt.Errorf("container %q uses network mode %q, not ttc", info.Name, info.NetworkMode)
	}
	return selector{container: info.ID, branch: target.branch}, nil, nil, nil
}

// placementOf returns the family that target names and the placement of its
// branch, with what the authority said of the branch, from one read of the
// authority, as a routed command's claim is validated: of the branch's records
// if target names its family by ID, as a published port's does once its
// family exists, or of every placement and branch, to find the family by
// name as resolvePlacementFamily does. With no authority to read but the
// placement catalog, it reads that, and returns no claim.
func (r daemonPortIngressRouter) placementOf(target selector) (string, *cluster.PlacementRecord, *claimedBranchAuthority, error) {
	placements := r.server.clusterPlacements
	source := r.server.distributedSource
	if source == nil || source.authority == nil {
		if placements == nil {
			return "", nil, nil, errors.New("placement catalog is unavailable")
		}
		records, err := placements.List()
		if err != nil {
			return "", nil, nil, fmt.Errorf("listing placements: %w", err)
		}
		family, err := placementFamilyIn(records, target.container)
		if err != nil {
			return "", nil, nil, err
		}
		placement, err := placements.Lookup(family, target.branch)
		if err != nil {
			return "", nil, nil, placementLookupError(target, err)
		}
		return family, placement, nil, nil
	}
	if isContainerID(target.container) {
		state, err := source.authority.AuthorityStateOf(cluster.ResolutionQuery(target.container, target.container, target.branch))
		if err != nil {
			return "", nil, nil, fmt.Errorf("loading placement authority: %w", err)
		}
		placement, err := state.PlacementOf(target.container, target.branch)
		if err == nil {
			return target.container, placement, &claimedBranchAuthority{family: target.container, branch: target.branch, state: state}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, nil, err
		}
		// A name of that form, or a branch the family does not have.
	}
	state, err := source.authority.AuthorityStateOf(cluster.AuthorityQuery{Placements: cluster.All[string](), Branches: cluster.All[string]()})
	if err != nil {
		return "", nil, nil, fmt.Errorf("loading placement authority: %w", err)
	}
	family, err := placementFamilyIn(state.PlacementList(), target.container)
	if err != nil {
		return "", nil, nil, err
	}
	placement, err := state.PlacementOf(family, target.branch)
	if err != nil {
		return "", nil, nil, placementLookupError(target, err)
	}
	return family, placement, &claimedBranchAuthority{family: family, branch: target.branch, state: state}, nil
}

// placementLookupError is err, of looking up the placement of target's
// branch, as a command of the branch says it: a branch without a placement
// does not exist, where a port command on a node of a cluster said "file does
// not exist".
func placementLookupError(target selector, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("branch %s does not exist", target)
	}
	return err
}

// isContainerID reports whether s has the form of a container's ID: 64
// lowercase hex digits.
func isContainerID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range []byte(s) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func (r daemonPortIngressRouter) serverStore() ttcbundle.Store {
	return ttcbundle.Store{Root: r.server.dataRoot, ActiveRoot: r.server.localRoot, CPUFeatures: r.server.cpuFeatures, CPUTopology: r.server.cpuTopology}
}

// Exists implements portIngressRouter.Exists, from the branch's placement in
// a cluster, or the family's record.
func (r daemonPortIngressRouter) Exists(target selector) error {
	if r.server == nil {
		return errors.New("published-port daemon is unavailable")
	}
	if r.server.clusterPlacements == nil {
		info, err := r.serverStore().LoadContainer(target.container)
		if err != nil {
			return err
		}
		if _, err := persistentBranchInfo(info, target.branch); err != nil {
			return fmt.Errorf("branch %s does not exist", target)
		}
		return nil
	}
	_, _, _, err := r.placementOf(target)
	return err
}

func (r daemonPortIngressRouter) ResolveFamily(container string) (string, error) {
	if r.server.clusterPlacements != nil {
		return resolvePlacementFamily(r.server.clusterPlacements, container)
	}
	info, err := r.serverStore().LoadContainer(container)
	if err != nil {
		return "", err
	}
	return info.ID, nil
}

// PublishPrepared installs a node-local ingress listener for a container that
// this daemon has prepared locally. A new clustered run reaches this point
// before its first placement record exists, so Publish cannot resolve it
// through the placement catalog yet. Connections accepted after publication
// still resolve placement on every dial and therefore follow later migration.
func (m *portIngressManager) PublishPrepared(info ttcbundle.ContainerInfo, branch string, binding ttcbundle.PortBinding) error {
	if info.NetworkMode != "ttc" {
		return fmt.Errorf("container %q uses network mode %q, not ttc", info.Name, info.NetworkMode)
	}
	record, err := persistentBranchInfo(info, branch)
	if err != nil {
		return err
	}
	if record.Quarantined {
		return fmt.Errorf("branch %q is quarantined", branch)
	}
	return m.publishResolved(selector{container: logicalFamilyID(info), branch: branch}, binding)
}

func (m *portIngressManager) publishResolved(target selector, binding ttcbundle.PortBinding) error {
	binding.BranchID = target.branch
	key := ingressPortKey(binding)
	m.mu.Lock()
	if _, ok := m.ports[key]; ok {
		m.mu.Unlock()
		return fmt.Errorf("published host endpoint %s is already active on this node", key)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(binding.HostIP, strconv.Itoa(int(binding.HostPort))))
	if err != nil {
		m.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	entry := &portIngressBinding{target: target, binding: binding, listener: listener, cancel: cancel}
	m.ports[key] = entry
	m.mu.Unlock()
	go m.serve(ctx, entry)
	return nil
}

// PublishPending reserves a node-local endpoint before a remotely placed run
// exists in the authority. The logical container name is resolved on every accepted
// connection, so the listener is useful as soon as the target commits its
// placement and continues to follow subsequent migrations.
func (m *portIngressManager) PublishPending(target selector, binding ttcbundle.PortBinding) error {
	if !m.Clustered() {
		return errors.New("pending ingress requires clustered TTC")
	}
	if binding.Protocol != "tcp" {
		return fmt.Errorf("unsupported published-port protocol %q", binding.Protocol)
	}
	return m.publishResolved(target, binding)
}

func (m *portIngressManager) removePending(target selector, binding ttcbundle.PortBinding) error {
	key := ingressPortKey(binding)
	m.mu.Lock()
	entry := m.ports[key]
	if entry == nil || entry.target != target || entry.binding.ContainerPort != binding.ContainerPort {
		m.mu.Unlock()
		return errIngressPortNotFound
	}
	delete(m.ports, key)
	m.mu.Unlock()
	entry.cancel()
	return entry.listener.Close()
}

func (m *portIngressManager) rollbackPrepared(prepared *preparedRunIngress) {
	if prepared == nil {
		return
	}
	for _, binding := range prepared.bindings {
		_ = m.removePending(prepared.target, binding)
	}
}

func (m *portIngressManager) serve(ctx context.Context, entry *portIngressBinding) {
	for {
		conn, err := entry.listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_ = m.forward(ctx, entry.target, uint16(entry.binding.ContainerPort), conn)
		}()
	}
}

func (m *portIngressManager) forward(ctx context.Context, target selector, port uint16, conn net.Conn) error {
	return m.router.Forward(ctx, target, port, conn)
}

func (r daemonPortIngressRouter) Forward(ctx context.Context, target selector, port uint16, conn net.Conn) error {
	target, placement, claim, err := r.resolve(target)
	if err != nil {
		return err
	}
	server := r.server
	owner := ""
	if placement != nil && server.clusterCapabilities != nil {
		owner = placement.OwnerNode
	}
	if owner == "" || server.clusterCapabilities == nil || owner == server.clusterCapabilities.NodeID {
		backend := directBackend(server.optionsFromRequest(), nil, io.Discard, io.Discard)
		server.configureVolumeBackend(backend)
		backend.nodeID = owner
		backend.distributedSource = server.distributedSource
		backend.claimedAuthority = claim
		guest, err := backend.openGuestPortStream(ctx, target, port)
		if err != nil {
			return err
		}
		defer guest.Close()
		return bridgePortStreams(ctx, conn, guest)
	}
	peer, err := server.distributedSource.peer(owner, false)
	if err != nil {
		return err
	}
	return peer.ProxyPort(ctx, target.container, target.branch, port, conn, conn)
}

func (r controlOnlyPortIngressRouter) Clustered() bool { return true }

// placements reads the placements of the authority state.
func (r controlOnlyPortIngressRouter) placements(ctx context.Context) (*cluster.AuthorityState, error) {
	if r.cluster == nil {
		return nil, errors.New("control-only cluster is unavailable")
	}
	return r.cluster.authorityState(ctx, cluster.AuthorityQuery{Placements: cluster.All[string]()})
}

func controlOnlyPlacement(state *cluster.AuthorityState, target selector) (cluster.PlacementRecord, error) {
	if state == nil {
		return cluster.PlacementRecord{}, errors.New("cluster authority is unavailable")
	}
	var found *cluster.PlacementRecord
	family := false
	for _, record := range state.Placements {
		if record.FamilyID != target.container && record.FamilyName != target.container {
			continue
		}
		family = true
		if record.BranchID != target.branch {
			continue
		}
		if found != nil && found.FamilyID != record.FamilyID {
			return cluster.PlacementRecord{}, fmt.Errorf("container name %q is ambiguous", target.container)
		}
		copy := record
		found = &copy
	}
	switch {
	case !family:
		// As every other command of a family that does not exist is refused,
		// where a port publish said the branch did not exist.
		return cluster.PlacementRecord{}, &ttcbundle.NotFoundError{Identifier: target.container}
	case found == nil:
		return cluster.PlacementRecord{}, fmt.Errorf("branch %s does not exist", target)
	}
	return *found, nil
}

func (r controlOnlyPortIngressRouter) Resolve(target selector) (selector, error) {
	placement, err := r.resolve(context.Background(), target)
	if err != nil {
		return selector{}, err
	}
	return selector{container: placement.FamilyID, branch: placement.BranchID}, nil
}

// resolve is Resolve, which returns the placement of the branch it resolves
// target to, and which Forward routes the connection by: one read of the
// authority, where a connection took two.
func (r controlOnlyPortIngressRouter) resolve(ctx context.Context, target selector) (cluster.PlacementRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	state, err := r.placements(ctx)
	if err != nil {
		return cluster.PlacementRecord{}, err
	}
	placement, err := controlOnlyPlacement(state, target)
	if err != nil {
		return cluster.PlacementRecord{}, err
	}
	if placement.State != cluster.PlacementRunning && placement.State != cluster.PlacementPaused {
		return cluster.PlacementRecord{}, fmt.Errorf("branch %q is %s", target.branch, placement.State)
	}
	if placement.Quarantined {
		return cluster.PlacementRecord{}, fmt.Errorf("branch %q is quarantined", target.branch)
	}
	info, err := (ttcbundle.Store{Root: r.root}).LoadContainer(placement.FamilyID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cluster.PlacementRecord{}, fmt.Errorf("loading published-port family metadata: %w", err)
	}
	if err == nil && info.NetworkMode != "ttc" {
		return cluster.PlacementRecord{}, fmt.Errorf("container %q uses network mode %q, not ttc", info.Name, info.NetworkMode)
	}
	return placement, nil
}

// Exists implements portIngressRouter.Exists, from a read of the
// authority's placements.
func (r controlOnlyPortIngressRouter) Exists(target selector) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	state, err := r.placements(ctx)
	if err != nil {
		return err
	}
	_, err = controlOnlyPlacement(state, target)
	return err
}

func (r controlOnlyPortIngressRouter) ResolveFamily(container string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	state, err := r.placements(ctx)
	if err != nil {
		return "", err
	}
	for _, record := range state.Placements {
		if record.FamilyID == container || record.FamilyName == container {
			return record.FamilyID, nil
		}
	}
	return "", &ttcbundle.NotFoundError{Identifier: container}
}

func (r controlOnlyPortIngressRouter) Forward(ctx context.Context, target selector, port uint16, conn net.Conn) error {
	placement, err := r.resolve(ctx, target)
	if err != nil {
		return err
	}
	for _, peer := range r.cluster.peerSnapshot() {
		if peer.nodeID == placement.OwnerNode {
			return peer.client.ProxyPort(ctx, placement.FamilyID, placement.BranchID, port, conn, conn)
		}
	}
	// Membership may have changed since the gateway's periodic refresh. Refresh
	// once before declaring a currently authoritative owner unreachable.
	refreshCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_ = r.cluster.refreshPeers(refreshCtx)
	cancel()
	for _, peer := range r.cluster.peerSnapshot() {
		if peer.nodeID == placement.OwnerNode {
			return peer.client.ProxyPort(ctx, placement.FamilyID, placement.BranchID, port, conn, conn)
		}
	}
	return fmt.Errorf("branch owner %q has no reachable control endpoint", placement.OwnerNode)
}

func (m *portIngressManager) List(container string) ([]ttcbundle.PortBinding, error) {
	family, err := m.router.ResolveFamily(container)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []ttcbundle.PortBinding
	for _, entry := range m.ports {
		entryFamily := entry.target.container
		if entryFamily != family {
			entryFamily, _ = m.router.ResolveFamily(entryFamily)
		}
		if entryFamily == family {
			result = append(result, entry.binding)
		}
	}
	return result, nil
}

// Exists refuses target, a branch, if it does not exist (see
// portIngressRouter.Exists).
func (m *portIngressManager) Exists(target selector) error {
	if m == nil || m.router == nil {
		return errors.New("published-port ingress is unavailable")
	}
	return m.router.Exists(target)
}

func (m *portIngressManager) Unpublish(target selector, binding ttcbundle.PortBinding) error {
	family, err := m.router.ResolveFamily(target.container)
	if err != nil {
		return err
	}
	binding.BranchID = target.branch
	key := ingressPortKey(binding)
	m.mu.Lock()
	entry := m.ports[key]
	entryFamily := ""
	if entry != nil {
		entryFamily = entry.target.container
		if entryFamily != family {
			entryFamily, _ = m.router.ResolveFamily(entryFamily)
		}
	}
	if entry == nil || entryFamily != family || entry.target.branch != target.branch || entry.binding.ContainerPort != binding.ContainerPort {
		m.mu.Unlock()
		return errIngressPortNotFound
	}
	delete(m.ports, key)
	m.mu.Unlock()
	entry.cancel()
	return entry.listener.Close()
}

func (m *portIngressManager) Clustered() bool {
	return m != nil && m.router != nil && m.router.Clustered()
}

// prepareRunIngress removes published-port options from a clustered run and
// returns the node-local listeners that the entry daemon must reserve. It also
// makes TTC's generated name explicit so a listener can refer to the logical
// container before the remote owner creates it.
func prepareRunIngress(args []string) ([]string, *preparedRunIngress, error) {
	if len(args) == 0 {
		return args, nil, nil
	}
	prefix := 1
	if args[0] == "container" {
		if len(args) < 2 || args[1] != "run" {
			return args, nil, nil
		}
		prefix = 2
	} else if args[0] != "run" {
		return args, nil, nil
	}
	clean := append([]string(nil), args[:prefix]...)
	name := ""
	networkMode := "none"
	var ports []string
	for i := prefix; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-" || arg == "" || arg[0] != '-' {
			clean = append(clean, args[i:]...)
			break
		}
		switch {
		case arg == "--name":
			if i+1 >= len(args) {
				return nil, nil, errors.New("--name requires a container name")
			}
			name = args[i+1]
			clean = append(clean, arg, name)
			i++
			continue
		case strings.HasPrefix(arg, "--name="):
			name = strings.TrimPrefix(arg, "--name=")
			clean = append(clean, arg)
			continue
		case arg == "--network" || arg == "--net":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("%s requires a network mode", arg)
			}
			networkMode = args[i+1]
			clean = append(clean, arg, networkMode)
			i++
			continue
		case strings.HasPrefix(arg, "--network="):
			networkMode = strings.TrimPrefix(arg, "--network=")
			clean = append(clean, arg)
			continue
		case strings.HasPrefix(arg, "--net="):
			networkMode = strings.TrimPrefix(arg, "--net=")
			clean = append(clean, arg)
			continue
		case arg == "-p" || arg == "--publish":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("%s requires a port binding", arg)
			}
			ports = append(ports, args[i+1])
			i++
			continue
		case strings.HasPrefix(arg, "--publish="):
			ports = append(ports, strings.TrimPrefix(arg, "--publish="))
			continue
		case strings.HasPrefix(arg, "-p="):
			ports = append(ports, strings.TrimPrefix(arg, "-p="))
			continue
		}
		clean = append(clean, arg)
		if placementOptionConsumesValue("run", arg) && !strings.Contains(arg, "=") && i+1 < len(args) {
			i++
			clean = append(clean, args[i])
		}
	}
	if len(ports) == 0 {
		return args, nil, nil
	}
	mode, err := parseNetworkMode(networkMode)
	if err != nil {
		return nil, nil, err
	}
	if mode != "ttc" {
		return nil, nil, errors.New("--publish requires --network=ttc")
	}
	bindings, err := parsePublishedPorts(ports)
	if err != nil {
		return nil, nil, err
	}
	if name == "" {
		name = "ttc-" + time.Now().UTC().Format("20060102T150405.000000000Z")
		withName := make([]string, 0, len(clean)+2)
		withName = append(withName, clean[:prefix]...)
		withName = append(withName, "--name", name)
		clean = append(withName, clean[prefix:]...)
	}
	return clean, &preparedRunIngress{target: selector{container: name, branch: defaultBranchID}, bindings: bindings}, nil
}

func (m *portIngressManager) prepareRun(args []string) ([]string, *preparedRunIngress, error) {
	clean, prepared, err := prepareRunIngress(args)
	if err != nil || prepared == nil {
		return clean, prepared, err
	}
	for i, binding := range prepared.bindings {
		if err := m.PublishPending(prepared.target, binding); err != nil {
			for _, installed := range prepared.bindings[:i] {
				_ = m.removePending(prepared.target, installed)
			}
			return nil, nil, fmt.Errorf("publishing ingress port: %w", err)
		}
	}
	return clean, prepared, nil
}

func (m *portIngressManager) Close() error {
	m.mu.Lock()
	entries := make([]*portIngressBinding, 0, len(m.ports))
	for _, entry := range m.ports {
		entries = append(entries, entry)
	}
	m.ports = make(map[string]*portIngressBinding)
	m.mu.Unlock()
	var result error
	for _, entry := range entries {
		entry.cancel()
		result = errors.Join(result, entry.listener.Close())
	}
	return result
}

func (b *runtimeBackend) openGuestPortStream(ctx context.Context, target selector, port uint16) (net.Conn, error) {
	resolved, info, err := b.resolveSelector(target)
	if err != nil {
		return nil, err
	}
	state, err := b.branchRuntimeState(resolved)
	if err != nil {
		return nil, err
	}
	if state != "running" && state != "paused" {
		return nil, fmt.Errorf("branch %q is %s", resolved.branch, state)
	}
	if embeddedRuntime(b.runsc) {
		return embeddedGuestPortStream(b.root, info.ID, resolved.branch, port)
	}
	// Keep this short-lived rendezvous socket with the daemon's other sockets,
	// whose short names fit the Unix socket path limit.
	file, err := os.CreateTemp(daemonRunDir(), "p")
	if err != nil {
		return nil, err
	}
	path := file.Name()
	file.Close()
	os.Remove(path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	defer func() {
		listener.Close()
		os.Remove(path)
	}()
	args := b.familyRunscArgs(info)
	args = append(args, "port-forward", "--ttc-allow-stopped-sandbox", "--branch="+resolved.branch, "--stream="+path, info.ID, strconv.Itoa(int(port)))
	command := runscCommand(b.runsc, args...)
	var diagnostic bytes.Buffer
	command.Stdout, command.Stderr = &diagnostic, &diagnostic
	if err := command.Start(); err != nil {
		return nil, err
	}
	if unixListener, ok := listener.(*net.UnixListener); ok {
		_ = unixListener.SetDeadline(time.Now().Add(5 * time.Second))
	}
	guest, acceptErr := listener.Accept()
	waitErr := command.Wait()
	if acceptErr != nil {
		return nil, fmt.Errorf("accepting guest port stream: %w: %s", acceptErr, diagnostic.String())
	}
	if waitErr != nil {
		guest.Close()
		return nil, fmt.Errorf("opening guest port stream: %w: %s", waitErr, diagnostic.String())
	}
	return guest, nil
}

// embeddedGuestPortStream opens a stream to port of the guest of branch in
// the family id, in ttcd's own process: it gives one end of a socket pair
// to the family's Sentry, which connects it to the port, and returns the
// other. The runtime's port-forward command, which did this before, cost a
// copy of ttcd started for each connection: 7.5 ms of the 11.5 to 12 ms a
// connection through a cluster's published port took.
func embeddedGuestPortStream(root, id, branch string, port uint16) (net.Conn, error) {
	c, err := loadEmbeddedContainer(root, id, container.LoadOpts{SkipCheck: true})
	if err != nil {
		return nil, fmt.Errorf("loading container: %v", err)
	}
	fds, err := cloexecStreamSocketpair()
	if err != nil {
		return nil, fmt.Errorf("opening guest port stream: %w", err)
	}
	local := os.NewFile(uintptr(fds[0]), "port-stream")
	defer local.Close()
	donated := os.NewFile(uintptr(fds[1]), "port-stream")
	defer donated.Close()
	// The end the Sentry writes takes the buffer the runtime's port-forward
	// command gives the end it donates.
	if err := unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_SNDBUF, portStreamBufferSize); err != nil {
		return nil, fmt.Errorf("setting guest port stream buffer: %w", err)
	}
	if err := c.PortForward(&sentryapi.PortForwardOpts{
		Port:                  port,
		BranchID:              branch,
		AllowStoppedContainer: true,
		FilePayload:           urpc.FilePayload{Files: []*os.File{donated}},
	}); err != nil {
		return nil, fmt.Errorf("opening guest port stream: %w", err)
	}
	return net.FileConn(local)
}

// portStreamBufferSize is runsc's portForwardSocketBufferSize.
const portStreamBufferSize = 1 << 20

func bridgePortStreams(ctx context.Context, a, b net.Conn) error {
	done := make(chan error, 2)
	copyOne := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if closer, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
		done <- err
	}
	go copyOne(a, b)
	go copyOne(b, a)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type daemonPortProxy struct{ backend *runtimeBackend }

func (p daemonPortProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/vnd.ttc.port-stream" {
		writePortProxyError(w, http.StatusUnsupportedMediaType, "invalid port stream content type")
		return
	}
	portValue, err := strconv.ParseUint(r.URL.Query().Get("port"), 10, 16)
	if err != nil || portValue == 0 {
		writePortProxyError(w, http.StatusBadRequest, "invalid container port")
		return
	}
	target := selector{container: r.URL.Query().Get("family"), branch: r.URL.Query().Get("branch")}
	if target.container == "" || target.branch == "" {
		writePortProxyError(w, http.StatusBadRequest, "invalid port target")
		return
	}
	guest, err := p.backend.openGuestPortStream(r.Context(), target, uint16(portValue))
	if err != nil {
		writePortProxyError(w, http.StatusConflict, err.Error())
		return
	}
	defer guest.Close()
	controller := http.NewResponseController(w)
	if err := controller.EnableFullDuplex(); err != nil {
		writePortProxyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/vnd.ttc.port-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	uploadDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(guest, r.Body)
		if closer, ok := guest.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
		close(uploadDone)
	}()
	buffer := make([]byte, 32<<10)
	for {
		n, readErr := guest.Read(buffer)
		if n > 0 {
			if _, err := w.Write(buffer[:n]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}

func writePortProxyError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
