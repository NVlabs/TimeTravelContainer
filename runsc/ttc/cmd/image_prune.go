// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sync"

	"gvisor.dev/gvisor/pkg/sentry/ttcchunk"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
)

// pruneRetainedImage drops from the image a rehydrated branch retains for its
// next dehydration the chunks its family uses no more. The Sentry frees a
// rehydrated chunk once every page of it has been rewritten or freed by every
// branch, and no dehydration will share any page of it; a chunk with a page
// still in use stays whole. The image moves to a new origin, whose tables are
// the old ones wherever nothing was dropped. Only a standalone daemon's
// images, which no other node holds, are pruned.
//
// Freeing chunks also frees the memory they held, and lets a rehydration's
// loader, which loads only what is touched, finish once what is left is
// loaded: it runs whether or not the branch's memory is all loaded.
func (b *runtimeBackend) pruneRetainedImage(containerID string, branch ttcbundle.BranchInfo) error {
	if b.nodeID != "" || b.snapshotGraph == nil || branch.DistributedGraphReferenceOperation != "" || branch.SnapshotID == 0 ||
		len(branch.MemoryRoots) == 0 || len(branch.MemoryRoots) != len(branch.MemoryRootObjects) {
		return nil
	}
	output, err := b.command("timetravel", containerID, "reclaim-image-chunks", branch.ID)
	if err != nil {
		return err
	}
	var reclaimed []string
	if err := json.Unmarshal(output, &reclaimed); err != nil {
		return fmt.Errorf("decoding the chunks the Sentry freed: %w", err)
	}
	stale := make(map[ttcsnapshot.ObjectID]bool, len(reclaimed))
	for _, encoded := range reclaimed {
		var id ttcchunk.ID
		decoded, err := hex.DecodeString(encoded)
		if err != nil || len(decoded) != len(id) {
			return fmt.Errorf("the Sentry freed chunk %q", encoded)
		}
		copy(id[:], decoded)
		// Chunks the Sentry received otherwise are none of the image's.
		if chunk, err := ttcchunk.GraphChunkObject(id); err == nil {
			stale[chunk] = true
		}
	}
	// The Sentry reports every chunk it freed until one is installed again:
	// walk the image only when it has freed more since the last walk.
	key := fmt.Sprintf("%s@%s/%d", containerID, branch.ID, branch.SnapshotID)
	if len(stale) == 0 || !prunedImages.walk(key, len(stale)) {
		return nil
	}
	roots := make([]ttcsnapshot.ObjectID, len(branch.MemoryRoots))
	for i := range branch.MemoryRoots {
		root, err := ttcsnapshot.ParseObjectID(branch.MemoryRootObjects[i])
		if err != nil {
			return err
		}
		roots[i] = root
	}
	staleHuge, dropped, err := staleImagePages(b.snapshotGraph, roots, stale)
	if err != nil || !dropped {
		return err
	}
	origin, sealState, built, err := b.allocateGraphSnapshotOrigin()
	if err != nil {
		return err
	}
	defer built()
	// Each root keeps its name within the origin's; a root left with
	// nothing goes.
	prefix := fmt.Sprintf("memory/%016x", uint64(origin))
	var names []string
	states := []ttcsnapshot.SnapshotState{ttcsnapshot.SnapshotWorking, ttcsnapshot.SnapshotSealedLocal}
	for i, root := range roots {
		name := prefix + "/" + path.Base(branch.MemoryRoots[i])
		// The tables are made graphTablesPerPruneTransaction at a time, each
		// batch from where the last stopped: made at once, the pages of an
		// image of 6 GiB took 282 MB.
		for from, more := uint64(0), true; more; {
			var tables []ttcsnapshot.NewMemoryTable
			tables, from, more, err = keptImageTables(b.snapshotGraph, root, from, name, stale, staleHuge[i])
			if err != nil {
				_ = b.releaseGraphMemoryRoots(names)
				return fmt.Errorf("reading the image to prune: %w", err)
			}
			if len(tables) == 0 {
				continue
			}
			if len(names) == 0 || names[len(names)-1] != name {
				names = append(names, name)
			}
			if err := b.snapshotGraph.CommitMemoryTables(origin, tables, nil, states...); err != nil {
				_ = b.releaseGraphMemoryRoots(names)
				return fmt.Errorf("writing the pruned image: %w", err)
			}
		}
	}
	store := b.containerStore()
	if len(names) == 0 {
		// Nothing the image holds is of use. Its control state goes once the
		// branch has loaded what it touched.
		if branch.ControlRoot != "" {
			prunedImages.forget(key)
			return nil
		}
		cleared, err := store.ClearBranchMemoryGraphIf(containerID, branch.ID, branch.SnapshotID, branch.MemoryRoots, branch.MemoryRootObjects, "")
		if err != nil || !cleared {
			return err
		}
		return b.releaseGraphMemoryRoots(branch.MemoryRoots)
	}
	if err := b.snapshotGraph.Seal(origin, sealState); err != nil {
		_ = b.releaseGraphMemoryRoots(names)
		return fmt.Errorf("sealing the pruned image: %w", err)
	}
	objects := make([]string, len(names))
	for i, name := range names {
		root, ok := b.snapshotGraph.Root(name)
		if !ok {
			_ = b.releaseGraphMemoryRoots(names)
			return fmt.Errorf("pruned image root %q was not created", name)
		}
		objects[i] = root.String()
	}
	replaced, err := store.ReplaceBranchMemoryGraphIf(containerID, branch.ID, branch.SnapshotID, branch.MemoryRoots, branch.MemoryRootObjects, uint64(origin), names, objects)
	if err != nil || !replaced {
		// A dehydration superseded the image meanwhile.
		return b.releaseGraphMemoryRoots(names)
	}
	prunedImages.forget(key)
	return b.releaseGraphMemoryRoots(branch.MemoryRoots)
}

// reclaimUnusedRestoredMemory has the Sentry of each family this node runs
// free the rehydrated chunks of its memory that no branch uses any more, as
// pruneRetainedImage has a standalone daemon's, but prunes no image, which
// other nodes may hold. A cluster node freed none: a branch remote-forked to
// it, whose memory arrives in such chunks, held what it rewrote twice for as
// long as it ran. It asks through every running or paused branch, as a branch
// may have a memory file of its own, and passes over one that cannot answer,
// as one being removed.
func (b *runtimeBackend) reclaimUnusedRestoredMemory() {
	var families []Family
	var err error
	if embeddedRuntime(b.runsc) {
		families, err = embeddedRuntimeFamilies(b.root, nil, true /* withoutMetrics */)
	} else {
		families, err = b.listRuntimeFamilies()
	}
	if err != nil {
		if b.stderr != nil {
			fmt.Fprintf(b.stderr, "ttcd: warning: listing the runtimes to free their unused restored memory: %v\n", err)
		}
		return
	}
	for _, family := range families {
		for _, branch := range family.Branches {
			switch normalizeLifecycleState(branch.State) {
			case "running", "paused":
				_, _ = b.command("timetravel", family.ID, "reclaim-image-chunks", branch.ID)
			}
		}
	}
}

// prunedImages has, by branch image, how many freed chunks the Sentry had
// reported when the image was last walked. It forgets them all when it holds
// maxPrunedImages, as it holds those of removed branches too: a forgotten
// image is walked once more.
var prunedImages prunedImageCounts

const maxPrunedImages = 1 << 14

type prunedImageCounts struct {
	mu     sync.Mutex
	counts map[string]int
}

// walk reports whether the image key is to be walked, with this many freed
// chunks reported, and records that it is.
func (p *prunedImageCounts) walk(key string, freed int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if previous, ok := p.counts[key]; ok && previous == freed {
		return false
	}
	if p.counts == nil || len(p.counts) >= maxPrunedImages {
		p.counts = make(map[string]int)
	}
	p.counts[key] = freed
	return true
}

func (p *prunedImageCounts) forget(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.counts, key)
}

// staleImagePages returns, for each of an image's roots in graph, the 2 MiB
// pages it maps a half of which is in a stale chunk, by index divided by
// pagesPerHugePage, and whether the image maps any page in one.
func staleImagePages(graph *ttcsnapshot.Store, roots []ttcsnapshot.ObjectID, stale map[ttcsnapshot.ObjectID]bool) ([]map[uint64]bool, bool, error) {
	staleHuge := make([]map[uint64]bool, len(roots))
	dropped := false
	for i, root := range roots {
		staleHuge[i] = make(map[uint64]bool)
		if err := graph.VisitMemoryPageRuns(root, func(first *ttcsnapshot.MemoryPageEntry, pages int) error {
			if stale[first.Location.Chunk] {
				dropped = true
				if first.Huge {
					staleHuge[i][first.Index/pagesPerHugePage] = true
				}
			}
			return nil
		}); err != nil {
			return nil, false, fmt.Errorf("reading the image to prune: %w", err)
		}
	}
	return staleHuge, dropped, nil
}

// errPruneBatchFull stops a visit of an image's pages once a batch of its
// tables is made.
var errPruneBatchFull = errors.New("a batch of the pruned image's tables is made")

// keptImageTables returns the tables, named name, that map the pages the
// memory tree at root maps from the page index from, up to
// graphTablesPerPruneTransaction of them, but for the pages in stale chunks
// and the 2 MiB pages a half of which is in one, staleHuge: the Sentry frees a
// 2 MiB page whole, and a half of one that it does not report is in use still
// as base pages of another image's. It returns, if more tables follow, the
// page index from which they do.
func keptImageTables(graph *ttcsnapshot.Store, root ttcsnapshot.ObjectID, from uint64, name string, stale map[ttcsnapshot.ObjectID]bool, staleHuge map[uint64]bool) ([]ttcsnapshot.NewMemoryTable, uint64, bool, error) {
	var tables []ttcsnapshot.NewMemoryTable
	next, more := uint64(0), false
	err := graph.VisitMemoryPageRunsFrom(root, from, func(first *ttcsnapshot.MemoryPageEntry, pages int) error {
		if stale[first.Location.Chunk] || first.Huge && staleHuge[first.Index/pagesPerHugePage] {
			return nil
		}
		index := first.Index / ttcsnapshot.PagesPerMemoryTable * ttcsnapshot.PagesPerMemoryTable
		if first.Index+uint64(pages) > index+ttcsnapshot.PagesPerMemoryTable {
			return fmt.Errorf("a run of %d pages from page index %#x spans tables", pages, first.Index)
		}
		if len(tables) == 0 || tables[len(tables)-1].Index != index {
			if len(tables) == graphTablesPerPruneTransaction {
				next, more = index, true
				return errPruneBatchFull
			}
			tables = append(tables, ttcsnapshot.NewMemoryTable{Root: name, Index: index})
		}
		table := &tables[len(tables)-1]
		if first.Huge {
			// A half of a 2 MiB page, the run of its table's pages, is given
			// by its first.
			half := ttcsnapshot.MemoryTableEntry{Location: first.Location, Identity: first.Identity, Huge: true}
			table.Half = &half
			return nil
		}
		for page := range pages {
			entry := first.Following(page)
			table.Entries = append(table.Entries, ttcsnapshot.MemoryTableEntry{
				Slot: uint8(entry.Index % ttcsnapshot.PagesPerMemoryTable), Location: entry.Location, Identity: entry.Identity,
			})
		}
		return nil
	})
	if err != nil && !errors.Is(err, errPruneBatchFull) {
		return nil, 0, false, err
	}
	return tables, next, more, nil
}

// graphTablesPerPruneTransaction bounds the tables one transaction of a prune
// maps, as graphTablesPerTransaction bounds an import's: 128 MiB of memory.
const graphTablesPerPruneTransaction = 128

// pagesPerHugePage is the number of page indexes of a 2 MiB page, whose
// halves an image maps by two tables.
const pagesPerHugePage = 2 * ttcsnapshot.PagesPerMemoryTable
