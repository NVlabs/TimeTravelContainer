// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/bits"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hostthread"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// GraphMemoryRoot identifies one MemoryFile radix root in a graph-native
// dehydration snapshot. ResourceID is empty for application memory.
type GraphMemoryRoot struct {
	ResourceID checkpoint.ResourceID
	Name       string
	Root       ttcsnapshot.ObjectID
}

// GraphImportResult describes one graph-native capture-stream import. The
// input is consumed chunk-by-chunk; all bulk data and liveness are represented
// by typed graph objects.
type GraphImportResult struct {
	Snapshot ttcsnapshot.SnapshotID
	Roots    []GraphMemoryRoot
	Chunks   uint64
	Pages    uint64
}

// GraphManifestResult adapts graph-native roots to the existing in-Sentry
// sparse installer while that installer is being generalized. Chunks maps the
// opaque process-local residency identity to the authoritative graph object;
// it is not a content checksum or a second persistent manifest.
type GraphManifestResult struct {
	Manifest Manifest
	Chunks   map[ID]ttcsnapshot.ObjectID
}

// graphImportCheckpointBytes bounds crash-recovery replay while importing a
// large memory image. Checkpointing after every small graph transaction would
// repeatedly rewrite the growing radix forest; 64 MiB, or the checkpoint's own
// size once it is larger, keeps that cost amortized while preventing one
// interrupted capture from leaving a WAL much longer than its checkpoint.
const graphImportCheckpointBytes = 64 << 20

func checkpointGraphImportIfNeeded(graph *ttcsnapshot.Store, threshold int64) error {
	if graph == nil || threshold <= 0 || !graph.CheckpointDue(threshold) {
		return nil
	}
	if err := graph.Checkpoint(); err != nil {
		return fmt.Errorf("checkpointing in-progress memory graph import: %w", err)
	}
	return nil
}

func resourceKey(id checkpoint.ResourceID) string {
	return id.ContainerName + "\x00" + id.Path
}

// importSnapshotGraph installs manifest and its immutable source chunks into
// graph. getChunk returns the pages of one capture object.
func importSnapshotGraph(graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, manifest Manifest, rootPrefix string, getChunk func(ID) (Chunk, error)) (GraphImportResult, error) {
	return importSnapshotGraphWithReusableStates(graph, data, origin, manifest, rootPrefix, getChunk, nil)
}

func importSnapshotGraphWithReusableStates(graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, manifest Manifest, rootPrefix string, getChunk func(ID) (Chunk, error), reusableStates []ttcsnapshot.SnapshotState) (GraphImportResult, error) {
	return importCapture(graph, data, origin, manifest, rootPrefix, captureSource{chunk: getChunk}, ttcsnapshot.MemoryReuse{States: reusableStates})
}

// captureSource yields the pages of a capture's objects to an import.
type captureSource struct {
	// need, when set, is told which slots of every object the graph lacks,
	// objects in ascending ID order, before any object is read, so that
	// only those are sent.
	need func(objects []ID, slots [][slotBitmapBytes]byte) error
	// chunk returns the pages of object id. It is called in ascending ID
	// order, only for objects some of whose slots the graph lacks. The
	// chunk may hold other pages too.
	chunk func(id ID) (Chunk, error)
	// finish, when set, is called once every object needed has been read,
	// to read what else the source carries and check that nothing follows.
	finish func() error
}

// importedResource is one MemoryFile of a capture and the memory tree its
// pages are mapped in.
type importedResource struct {
	id   checkpoint.ResourceID
	root string
}

// importedObject is one capture object: a version of a logical chunk.
type importedObject struct {
	id      ID
	logical pgalloc.LogicalChunkID
	// resource is the index of the resource whose pages the object holds.
	resource int
	// mapped has the slots the capture maps, and slots the pages in them, in
	// slot order; but a half of a 2 MiB page maps every slot, and slots has
	// only its first page, whose identity and location the others continue.
	mapped [slotBitmapBytes]byte
	slots  []importedSlot
	// missing has the slots whose pages the graph does not hold yet.
	missing [slotBitmapBytes]byte
	// huge is true if the object is a half of a 2 MiB page, whose pages are
	// stored together, in a chunk of their own, or shared together.
	huge bool
}

// slot returns the page in a slot the capture maps, of an object that is not
// a half of a 2 MiB page.
func (object *importedObject) slot(slot uint8) *importedSlot {
	return &object.slots[countBitsBelow(&object.mapped, slot)]
}

// page returns the identity of the page in a slot the capture maps, and where
// its bytes are to be.
func (object *importedObject) page(slot uint8) (ttcsnapshot.MemoryPageIdentity, ttcsnapshot.MemoryPageLocation) {
	if !object.huge {
		page := object.slot(slot)
		return page.identity, page.location
	}
	// Kept for each of its 256 pages, the pages of 6 GiB of 2 MiB pages took
	// 126 MB.
	first := &object.slots[0]
	identity, location := first.identity, first.location
	identity.LogicalSequence += uint64(slot)
	identity.VersionSequence += uint64(slot)
	if !location.Chunk.IsZero() {
		location.Page += slot
	}
	return identity, location
}

// importedSlot is the page in one slot of a capture object: its identity and
// where its bytes are to be.
type importedSlot struct {
	identity ttcsnapshot.MemoryPageIdentity
	location ttcsnapshot.MemoryPageLocation
}

// number returns the slot's number in its object.
func (slot *importedSlot) number() uint8 {
	return uint8(slot.identity.LogicalSequence % PagesPerChunk)
}

// importedMapping is one place a page is mapped: page index of a resource's
// tree; or, of a half of a 2 MiB page, the 256 from index, which slot 0 of its
// object begins.
type importedMapping struct {
	resource int
	index    uint64
	object   *importedObject
	slot     uint8
}

// pages returns how many page indexes mapping maps.
func (mapping *importedMapping) pages() uint64 {
	if mapping.object.huge {
		return PagesPerChunk
	}
	return 1
}

// graphTablesPerTransaction bounds the tables one transaction maps, 128 MiB
// of memory, unless they write less journal than graphTransactionJournalBytes,
// as tables the graph shares do.
const graphTablesPerTransaction = 128

// graphTransactionJournalBytes is about what a transaction of
// graphTablesPerTransaction new tables writes.
const graphTransactionJournalBytes = 2 << 20

// graphTablesPerTransactionLimit bounds the tables one transaction maps
// however little the last wrote. Tables the graph shared may be followed by
// tables it does not, a publication having changed meanwhile the origins a
// capture may share: a batch of all the 1,408 tables left after the first
// of a 1.5 GiB branch's wrote 18 MB, where a transaction may write 8 MiB.
// As many new tables as this write about 4 MiB.
const graphTablesPerTransactionLimit = 2 * graphTablesPerTransaction

// graphHugeTablesPerTransaction bounds the tables of halves of 2 MiB pages
// one transaction maps, however few the last mapped. Such a table writes
// about 90 bytes, shared or not, and as many as this about 90 KB; mapped
// graphTablesPerTransactionLimit at a time, the 6,153 tables of a 6 GiB
// branch of 2 MiB pages took 25 transactions, each synced.
const graphHugeTablesPerTransaction = 4 * graphTablesPerTransactionLimit

// leadingHugeHalfTables returns how many of tables lead, up to
// graphHugeTablesPerTransaction, that map halves of 2 MiB pages.
func leadingHugeHalfTables(tables []ttcsnapshot.NewMemoryTable) int {
	n := 0
	for n < len(tables) && n < graphHugeTablesPerTransaction && tables[n].Half != nil {
		n++
	}
	return n
}

// nextGraphTableBatch returns how many tables the next transaction maps, of
// remaining, after one that mapped tables and wrote written bytes: as many as
// would write what graphTablesPerTransaction new tables do, within
// graphTablesPerTransactionLimit.
func nextGraphTableBatch(written, tables, remaining int64) int {
	batch := int64(graphTablesPerTransaction)
	if written > 0 && tables > 0 {
		perTable := max(written/tables, 1)
		batch = max(graphTransactionJournalBytes/perTable, graphTablesPerTransaction)
	}
	return int(max(min(batch, graphTablesPerTransactionLimit, remaining), 1))
}

// heldPinComponent names the pins under which a capture holds the pages it
// shares with other origins until its trees refer to them:
// <rootPrefix>/held/<chunk>.
const heldPinComponent = "held"

// IsHeldPagePin reports whether name is a pin under which a capture held pages
// it shared with another origin. Only the capture needs it, so one that
// outlives its capture's import was left by a process that stopped during it.
func IsHeldPagePin(name string) bool {
	parent, chunk := path.Split(name)
	if !strings.HasSuffix(parent, "/"+heldPinComponent+"/") {
		return false
	}
	_, err := ttcsnapshot.ParseObjectID(chunk)
	return err == nil
}

// ReleaseHeldPagePins deletes pins under which a capture held pages it shared
// with other origins. An origin whose reference ledger is frozen while it is
// handed off refuses the deletion until the handoff ends, which may be after
// the capture: the pins are then deleted in the background once it has, so
// that they don't keep the origin's pages referenced for good. If that fails
// otherwise, IsHeldPagePin identifies the pins when the process next starts.
func ReleaseHeldPagePins(graph *ttcsnapshot.Store, pins []string) error {
	err := graph.DeletePins(pins)
	if !errors.Is(err, ttcsnapshot.ErrSnapshotLedgerFrozen) {
		return err
	}
	go func() {
		for delay := 10 * time.Millisecond; errors.Is(err, ttcsnapshot.ErrSnapshotLedgerFrozen); delay = min(2*delay, 5*time.Second) {
			time.Sleep(delay)
			err = graph.DeletePins(pins)
		}
	}()
	return nil
}

// chunkInstallers is how many chunks an import writes at once. Written one at
// a time, by the goroutine that read their pages, the 6,144 chunks of a 6 GiB
// branch took 2 of the 3.3 s its dehydration streamed them for, while the
// Sentry waited to send more.
const chunkInstallers = 4

// chunkSyncers is how many chunks an import syncs at once, each once it is
// written, while the rest stream. Synced after the last was written, 64 at a
// time, the 6,144 chunks of a 6 GiB branch took 0.43 s on ext4, most of it
// waiting for journal commits, their data written back already. Synced as
// they were written, the branch's dehydration took 0.2 s less 4 to 16 at a
// time, and 0.1 s less 64 at a time, which slowed the writes.
const chunkSyncers = 8

// chunkTailSyncers is how many chunks an import syncs at once after the last
// is written, as many as it synced all of them with before it synced each
// once written: where a sync takes long, the syncs may fall behind the
// writes, and those left are not synced fewer at a time than then.
const chunkTailSyncers = 64

// chunkInstaller installs the chunks an import packs, chunkInstallers at a
// time, each from a buffer of its own, while the import reads the pages of
// the next.
type chunkInstaller struct {
	data *ttcsnapshot.LocalDataStore
	// free holds the buffers that no chunk is packed in or written from.
	free chan *packedChunk
	work chan *packedChunk
	done sync.WaitGroup
	// written holds the chunks written and not yet synced, which syncers
	// make durable: chunkSyncers at a time while chunks are written, and
	// chunkTailSyncers once the last is. It has room for all of them, so
	// that no install waits for a sync.
	written chan ttcsnapshot.ObjectID
	syncing sync.WaitGroup

	// err is the error of the first install or sync that failed, if one
	// has.
	mu  sync.Mutex
	err error
}

// packedChunk is a chunk being packed or written: its pages that are not
// zero are its extents, which refer to data.
type packedChunk struct {
	id      ttcsnapshot.ObjectID
	data    []byte
	extents []ttcsnapshot.Extent
}

// newChunkInstaller returns an installer of an import's chunks, of which
// there are chunks, into data.
func newChunkInstaller(data *ttcsnapshot.LocalDataStore, chunks int) *chunkInstaller {
	installers := min(chunkInstallers, chunks)
	installer := &chunkInstaller{
		data: data,
		// One buffer more than are written, for the chunk being packed.
		free:    make(chan *packedChunk, installers+1),
		work:    make(chan *packedChunk, installers),
		written: make(chan ttcsnapshot.ObjectID, chunks),
	}
	if installers == 0 {
		return installer
	}
	for range installers + 1 {
		installer.free <- &packedChunk{data: make([]byte, ttcsnapshot.MemoryChunkBytes)}
	}
	installer.done.Add(installers)
	for range installers {
		go installer.run()
	}
	syncers := min(chunkSyncers, chunks)
	installer.syncing.Add(syncers)
	for range syncers {
		go installer.sync()
	}
	return installer
}

func (installer *chunkInstaller) run() {
	defer installer.done.Done()
	hostthread.SyscallsEnd()
	for chunk := range installer.work {
		if installer.error() == nil {
			if err := installer.data.InstallExtentsDeferred(chunk.id, ttcsnapshot.MemoryChunkBytes, chunk.extents); err != nil {
				installer.fail(fmt.Errorf("installing graph memory chunk %s: %w", chunk.id, err))
			} else {
				installer.written <- chunk.id
			}
		}
		chunk.extents = chunk.extents[:0]
		installer.free <- chunk
	}
}

// sync makes the contents of the chunks written durable, each once it is,
// until the last is.
func (installer *chunkInstaller) sync() {
	defer installer.syncing.Done()
	hostthread.SyscallsEnd()
	for id := range installer.written {
		if installer.error() == nil {
			if err := installer.data.SyncObjectContents(id); err != nil {
				installer.fail(fmt.Errorf("syncing graph memory chunk %s: %w", id, err))
			}
		}
	}
}

// fail records err, unless an install or sync failed before.
func (installer *chunkInstaller) fail(err error) {
	installer.mu.Lock()
	defer installer.mu.Unlock()
	if installer.err == nil {
		installer.err = err
	}
}

func (installer *chunkInstaller) error() error {
	installer.mu.Lock()
	defer installer.mu.Unlock()
	return installer.err
}

// next returns a buffer in which to pack chunk id, once one is free, unless
// an install has failed.
func (installer *chunkInstaller) next(id ttcsnapshot.ObjectID) (*packedChunk, error) {
	chunk := <-installer.free
	if err := installer.error(); err != nil {
		installer.free <- chunk
		return nil, err
	}
	chunk.id = id
	return chunk, nil
}

// install writes chunk, packed in a buffer from next, unless an install has
// failed.
func (installer *chunkInstaller) install(chunk *packedChunk) error {
	if err := installer.error(); err != nil {
		chunk.extents = chunk.extents[:0]
		installer.free <- chunk
		return err
	}
	installer.work <- chunk
	return nil
}

// wait waits for the chunks being written and synced, and returns the error
// of the first install or sync that failed. It is called once, after the last
// install, and none runs after it returns, nor any sync. Once it returns
// nil, every chunk given to install is written, and its contents are
// durable.
func (installer *chunkInstaller) wait() error {
	close(installer.work)
	installer.done.Wait()
	close(installer.written)
	for range min(chunkTailSyncers-chunkSyncers, len(installer.written)) {
		installer.syncing.Add(1)
		go installer.sync()
	}
	installer.syncing.Wait()
	return installer.error()
}

// importCapture installs manifest's pages into graph under rootPrefix, one
// memory tree per resource. Pages the graph already holds, by the identity the
// guest's memory manager gave them, are shared rather than stored again, and
// so is any table they fill exactly; only the others are read from source.
// New pages are packed into as few new chunks as hold them, and mapped once
// all are durable, in bounded transactions.
func importCapture(graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, manifest Manifest, rootPrefix string, source captureSource, reuse ttcsnapshot.MemoryReuse) (_ GraphImportResult, retErr error) {
	if graph == nil || data == nil || origin == 0 || rootPrefix == "" || source.chunk == nil {
		return GraphImportResult{}, errors.New("invalid TTC memory graph import")
	}
	if graph.HasRootUnder(rootPrefix) {
		return GraphImportResult{}, fmt.Errorf("memory graph root prefix %q is already in use", rootPrefix)
	}
	objects, resources, mappings, err := planCaptureImport(manifest, rootPrefix)
	if err != nil {
		return GraphImportResult{}, err
	}
	var pins []string
	defer func() {
		if len(pins) != 0 {
			if err := ReleaseHeldPagePins(graph, pins); err != nil && retErr == nil {
				retErr = fmt.Errorf("releasing the memory pages a capture shares: %w", err)
			}
		}
		if retErr == nil {
			return
		}
		for _, resource := range resources {
			if _, exists := graph.Root(resource.root); exists {
				_ = graph.DeleteRoot(resource.root)
			}
		}
		for {
			collected, err := graph.Collect(4096)
			if err != nil || collected == 0 {
				break
			}
		}
		_, _, _ = data.ReclaimUnreferenced(graph)
	}()

	// Find the pages the graph holds already, and hold them until the new
	// trees refer to them: by the runs of each object's pages whose
	// identities continue the page's before, and a half of a 2 MiB page as
	// one run. held has, for each run, its object and the index of its first
	// page among the object's slots, and for a half, how many of its pages
	// the graph holds in one half of a 2 MiB page, each at its slot.
	type heldRun struct {
		object *importedObject
		first  int
		whole  int
	}
	var runs []ttcsnapshot.MemoryPageRun
	var held []heldRun
	for _, object := range objects {
		if object.huge {
			runs = append(runs, ttcsnapshot.MemoryPageRun{First: object.slots[0].identity, Pages: PagesPerChunk, Huge: true})
			held = append(held, heldRun{object: object})
			continue
		}
		for index := range object.slots {
			if last := len(runs) - 1; index != 0 && runs[last].ContinuedBy(&object.slots[index].identity) {
				runs[last].Pages++
				continue
			}
			runs = append(runs, ttcsnapshot.MemoryPageRun{First: object.slots[index].identity, Pages: 1})
			held = append(held, heldRun{object: object, first: index})
		}
	}
	pins, err = graph.HoldMemoryPageRunsReusing(rootPrefix+"/"+heldPinComponent, runs, reuse, func(run, page int, location ttcsnapshot.MemoryPageLocation) {
		owner := &held[run]
		if !owner.object.huge {
			owner.object.slots[owner.first+page].location = location
			return
		}
		first := &owner.object.slots[0].location
		if page == 0 {
			*first = location
		}
		if location.Huge && int(location.Page) == page && location.Chunk == first.Chunk {
			owner.whole++
		}
	})
	if err != nil {
		return GraphImportResult{}, err
	}
	for index := range held {
		object := held[index].object
		if object.huge {
			// A half of a 2 MiB page is shared only whole, from a half of
			// one, and stored whole otherwise.
			if held[index].whole != PagesPerChunk {
				object.slots[0].location = ttcsnapshot.MemoryPageLocation{}
				object.missing = object.mapped
			}
			continue
		}
		for page := range runs[index].Pages {
			if slot := &object.slots[held[index].first+page]; slot.location.Chunk.IsZero() {
				setBit(&object.missing, slot.number())
			}
		}
	}
	if source.need != nil {
		ids := make([]ID, len(objects))
		slots := make([][slotBitmapBytes]byte, len(objects))
		for index, object := range objects {
			ids[index] = object.id
			slots[index] = object.missing
		}
		if err := source.need(ids, slots); err != nil {
			return GraphImportResult{}, err
		}
	}

	// The pages the graph lacks are packed into new chunks, in object and
	// slot order, the order the source sends them in, so that each chunk is
	// written whole, at once. A chunk per object, its pages at their slots,
	// held a fork's scattered writes a few pages to a file, between holes,
	// which a disk writes a tenth as fast. An object's pages share one chunk,
	// as rehydration loads memory a logical chunk at a time: an object that
	// does not fit where the chunk has room left starts the next, and the
	// room is left a hole. So does an object of another resource than the
	// chunk's, as rehydration installs a chunk in one resource's MemoryFile.
	var incomplete []*importedObject
	var starts []int
	position, resource := 0, -1
	for _, object := range objects {
		count := countBits(&object.missing)
		if count == 0 {
			continue
		}
		if used := position % PagesPerChunk; used != 0 && (used+count > PagesPerChunk || object.resource != resource) {
			position += PagesPerChunk - used
		}
		incomplete = append(incomplete, object)
		starts = append(starts, position)
		position += count
		resource = object.resource
	}
	var chunks []ttcsnapshot.ObjectID
	if position != 0 {
		kinds := make([]ttcsnapshot.ObjectKind, (position+PagesPerChunk-1)/PagesPerChunk)
		for index := range kinds {
			kinds[index] = ttcsnapshot.ObjectKindMemoryChunk
		}
		var err error
		if chunks, err = graph.ReserveObjects(origin, kinds); err != nil {
			return GraphImportResult{}, err
		}
		for index, object := range incomplete {
			position := starts[index]
			if object.huge {
				// It begins a chunk, as it fills one.
				object.slots[0].location = ttcsnapshot.MemoryPageLocation{Chunk: chunks[position/PagesPerChunk], Page: uint8(position % PagesPerChunk), Huge: true}
				continue
			}
			for index := range object.slots {
				if slot := &object.slots[index]; hasBit(&object.missing, slot.number()) {
					slot.location = ttcsnapshot.MemoryPageLocation{Chunk: chunks[position/PagesPerChunk], Page: uint8(position % PagesPerChunk), Huge: object.huge}
					position++
				}
			}
		}
	}
	// The tables are planned while the pages stream, as the source waits to
	// send them meanwhile: planning those of a 6 GiB branch took 100 ms. The
	// stream reads the objects and their slots, as planning does, and
	// changes neither. They are planned a part at a time, a few parts ahead
	// of the transactions that map them: planned whole, their entries took
	// 104 bytes for each 4 KiB page mapped, 78 MB of the 250 MB an import of
	// 3 GiB held at once.
	parts := make(chan plannedTables, plannedTablePartsAhead)
	stopPlanning := make(chan struct{})
	defer close(stopPlanning)
	go func() {
		defer close(parts)
		planner := newCaptureTablePlanner(resources, mappings, chunks)
		for {
			part, ok := planner.next(plannedTablePartEntries)
			if !ok {
				return
			}
			select {
			case parts <- part:
			case <-stopPlanning:
				return
			}
		}
	}()

	// Collection must not see an installed chunk before a transaction naming
	// it commits, or it would remove it as unreferenced.
	if err := data.WithGraphMutation(func() error {
		// Each new chunk is filled as the objects with its pages are read,
		// and installed once full, while the next are read. Its zero pages
		// are holes.
		installer := newChunkInstaller(data, len(chunks))
		// No chunk is written once the mutation ends, however it does.
		waited := false
		defer func() {
			if !waited {
				_ = installer.wait()
			}
		}()
		// filled is how many chunks are full, and packing the next one's
		// buffer, once one of its pages has been read.
		filled := 0
		var packing *packedChunk
		pack := func() (*packedChunk, error) {
			if packing == nil {
				chunk, err := installer.next(chunks[filled])
				if err != nil {
					return nil, err
				}
				packing = chunk
			}
			return packing, nil
		}
		install := func() error {
			chunk, err := pack()
			if err != nil {
				return err
			}
			packing = nil
			filled++
			return installer.install(chunk)
		}
		var pages []Page
		for _, object := range incomplete {
			// The chunk's pages are read into the source's buffer, and so are
			// copied before the next object is read.
			chunk, err := source.chunk(object.id)
			if err != nil {
				return fmt.Errorf("reading memory chunk %s: %w", object.id, err)
			}
			if pages, err = object.missingPages(chunk, pages); err != nil {
				return err
			}
			for _, page := range pages {
				_, location := object.page(page.Slot)
				for filled < len(chunks) && location.Chunk != chunks[filled] {
					if err := install(); err != nil {
						return err
					}
				}
				if filled == len(chunks) {
					return fmt.Errorf("memory chunk %s slot %d is packed out of order", object.id, page.Slot)
				}
				if !page.Zero {
					packed, err := pack()
					if err != nil {
						return err
					}
					offset := int(location.Page) * hostarch.PageSize
					copy(packed.data[offset:offset+hostarch.PageSize], page.Data)
					packed.extents = append(packed.extents, ttcsnapshot.Extent{Offset: int64(offset), Data: packed.data[offset : offset+hostarch.PageSize]})
				}
			}
		}
		for filled < len(chunks) {
			if err := install(); err != nil {
				return err
			}
		}
		waited = true
		if err := installer.wait(); err != nil {
			return err
		}
		// The chunks must be durable before a transaction naming them is.
		// Their contents are, each synced once written, while the rest
		// streamed; their names are next.
		if err := data.SyncObjectNames(chunks); err != nil {
			return fmt.Errorf("syncing graph memory chunks: %w", err)
		}
		// tables are the tables planned and not yet mapped, and newChunks
		// the new chunks each refers to first.
		var tables []ttcsnapshot.NewMemoryTable
		var newChunks [][]ttcsnapshot.ObjectID
		// take plans tables until there are n, unless fewer are left.
		take := func(n int) {
			for len(tables) < n {
				part, ok := <-parts
				if !ok {
					return
				}
				tables = append(tables, part.tables...)
				newChunks = append(newChunks, part.newChunks...)
			}
		}
		// leadingHalves is leadingHugeHalfTables of the tables left, which
		// it plans as far as it has to.
		leadingHalves := func() int {
			for {
				n := leadingHugeHalfTables(tables)
				if n < len(tables) || n == graphHugeTablesPerTransaction {
					return n
				}
				planned := len(tables)
				if take(planned + 1); len(tables) == planned {
					return n
				}
			}
		}
		batch := max(graphTablesPerTransaction, leadingHalves())
		for {
			if take(batch); len(tables) == 0 {
				break
			}
			end := min(batch, len(tables))
			var chunks []ttcsnapshot.ObjectID
			for _, table := range newChunks[:end] {
				chunks = append(chunks, table...)
			}
			before := graph.JournalBytes()
			if err := graph.CommitMemoryTablesReusing(origin, tables[:end], chunks, reuse); err != nil {
				return fmt.Errorf("committing graph memory tables: %w", err)
			}
			written := graph.JournalBytes() - before
			// The tables mapped are let go, and so their part's entries once
			// all its tables are.
			clear(tables[:end])
			clear(newChunks[:end])
			tables, newChunks = tables[end:], newChunks[end:]
			// Tables the graph shares write little: more go in the next
			// transaction, as do tables of halves of 2 MiB pages, which
			// write little either way. A checkpoint meanwhile leaves the
			// journal shorter.
			batch = max(nextGraphTableBatch(written, int64(end), math.MaxInt64), leadingHalves())
			if err := checkpointGraphImportIfNeeded(graph, graphImportCheckpointBytes); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return GraphImportResult{}, err
	}
	if source.finish != nil {
		if err := source.finish(); err != nil {
			return GraphImportResult{}, err
		}
	}

	result := GraphImportResult{Snapshot: origin, Chunks: uint64(len(objects))}
	for _, mapping := range mappings {
		result.Pages += mapping.pages()
	}
	for _, resource := range resources {
		root, ok := graph.Root(resource.root)
		if !ok {
			return GraphImportResult{}, fmt.Errorf("memory resource root %q was not created", resource.root)
		}
		result.Roots = append(result.Roots, GraphMemoryRoot{ResourceID: resource.id, Name: resource.root, Root: root})
	}
	for {
		collected, err := graph.Collect(4096)
		if err != nil {
			return GraphImportResult{}, err
		}
		if collected == 0 {
			break
		}
	}
	if _, _, err := data.ReclaimUnreferenced(graph); err != nil {
		return GraphImportResult{}, err
	}
	return result, nil
}

// planCaptureImport derives from manifest every page of the capture, with its
// identity, by object in ascending ID order; the capture's resources, each with
// its root under rootPrefix; and the places the pages are mapped, by resource
// and page index.
func planCaptureImport(manifest Manifest, rootPrefix string) ([]*importedObject, []*importedResource, []importedMapping, error) {
	resourceIndexes := make(map[checkpoint.ResourceID]int)
	var resources []*importedResource
	// The runs of a resource are adjacent, as are, but for pages mapped
	// twice, those of an object: each is looked up once while they are, not
	// once for each run, which took a third of the time a capture of
	// scattered pages was planned in.
	for position := range manifest.Runs {
		id := manifest.Runs[position].ResourceID
		if position > 0 && id == manifest.Runs[position-1].ResourceID {
			continue
		}
		if _, ok := resourceIndexes[id]; !ok {
			resourceIndexes[id] = len(resources)
			resources = append(resources, &importedResource{id: id})
		}
	}
	slices.SortFunc(resources, func(left, right *importedResource) int {
		return strings.Compare(resourceKey(left.id), resourceKey(right.id))
	})
	for index, resource := range resources {
		resourceIndexes[resource.id] = index
		resource.root = fmt.Sprintf("%s/resource-%04x", rootPrefix, index)
	}

	// Each object's slots are counted first, so that all are allocated at
	// once.
	objectIndexes := make(map[ID]int)
	var objects []*importedObject
	var capacities []int
	runObjects := make([]int, len(manifest.Runs))
	pages := 0
	resource, resourceID := -1, checkpoint.ResourceID{}
	index := -1
	for position := range manifest.Runs {
		run := &manifest.Runs[position]
		if run.References == 0 {
			return nil, nil, nil, fmt.Errorf("memory chunk %s is mapped with zero references", run.Object)
		}
		if run.Pages == 0 || uint16(run.FirstSlot)+run.Pages > PagesPerChunk {
			return nil, nil, nil, fmt.Errorf("memory chunk %s has a run of %d pages from slot %d", run.Object, run.Pages, run.FirstSlot)
		}
		if run.ObjectPage != run.FirstSlot {
			return nil, nil, nil, fmt.Errorf("capture object %s holds slot %d at page %d", run.Object, run.FirstSlot, run.ObjectPage)
		}
		if run.FirstPage.Allocator != run.Logical.Allocator || run.FirstPage.Sequence != run.Logical.Sequence*PagesPerChunk+uint64(run.FirstSlot) {
			return nil, nil, nil, fmt.Errorf("memory chunk %s maps page %+v at slot %d of logical chunk %+v", run.Object, run.FirstPage, run.FirstSlot, run.Logical)
		}
		if resource < 0 || run.ResourceID != resourceID {
			resource, resourceID = resourceIndexes[run.ResourceID], run.ResourceID
		}
		ok := index >= 0 && objects[index].id == run.Object
		if !ok {
			index, ok = objectIndexes[run.Object]
		}
		if run.Huge && (run.FirstSlot != 0 || run.Pages != PagesPerChunk || run.OldOffset%SparseHalfBytes != 0 ||
			run.FirstVersion.Sequence%PagesPerChunk != 0 || run.FirstVersion.Sequence/PagesPerChunk%2 != run.Logical.Sequence%2) {
			// Its table, which it fills alone, is refused once it is stored.
			return nil, nil, nil, fmt.Errorf("capture object %s is no half of a 2 MiB page: %+v", run.Object, *run)
		}
		if !ok {
			index = len(objects)
			objectIndexes[run.Object] = index
			objects = append(objects, &importedObject{id: run.Object, logical: run.Logical, resource: resource, huge: run.Huge})
			capacities = append(capacities, 0)
		} else if objects[index].huge || run.Huge {
			// A half of a 2 MiB page is its object's only run.
			return nil, nil, nil, fmt.Errorf("capture object %s holds a half of a 2 MiB page and more", run.Object)
		} else if objects[index].logical != run.Logical {
			return nil, nil, nil, fmt.Errorf("memory chunk %s has logical coordinates %+v and %+v", run.Object, objects[index].logical, run.Logical)
		} else if objects[index].resource != resource {
			return nil, nil, nil, fmt.Errorf("memory chunk %s spans resources", run.Object)
		}
		runObjects[position] = index
		if run.Huge {
			capacities[index] = 1
			pages++
			continue
		}
		capacities[index] = min(capacities[index]+int(run.Pages), PagesPerChunk)
		pages += int(run.Pages)
	}
	slots := 0
	for _, capacity := range capacities {
		slots += capacity
	}
	slab := make([]importedSlot, slots)
	for index, object := range objects {
		object.slots = slab[:0:capacities[index]]
		slab = slab[capacities[index]:]
	}

	mappings := make([]importedMapping, 0, pages)
	// sorted is whether mappings are in resource and page index order, as
	// each run's are.
	sorted := true
	resource, resourceID = -1, checkpoint.ResourceID{}
	for position := range manifest.Runs {
		run := &manifest.Runs[position]
		if resource < 0 || run.ResourceID != resourceID {
			resource, resourceID = resourceIndexes[run.ResourceID], run.ResourceID
		}
		object := objects[runObjects[position]]
		pageIndex := run.OldOffset / hostarch.PageSize
		if last := len(mappings) - 1; last >= 0 && (mappings[last].resource > resource || mappings[last].resource == resource && mappings[last].index > pageIndex) {
			sorted = false
		}
		if object.huge {
			// Its only run.
			for index := range object.mapped {
				object.mapped[index] = 0xff
			}
			object.slots = append(object.slots, importedSlot{identity: ttcsnapshot.MemoryPageIdentity{
				LogicalAllocator: [16]byte(run.Logical.Allocator),
				LogicalSequence:  run.Logical.Sequence * PagesPerChunk,
				VersionAllocator: [16]byte(run.FirstVersion.Allocator),
				VersionSequence:  run.FirstVersion.Sequence,
				References:       run.References,
			}})
			mappings = append(mappings, importedMapping{resource: resource, index: pageIndex, object: object})
			continue
		}
		// A run past the slots its object maps yet, as an object's runs are
		// unless a page is mapped twice, appends its pages' slots to theirs.
		// Inserted a page at a time, the pages of a 6 GiB branch took a
		// third of the time its import was planned in.
		if countBitsBelow(&object.mapped, run.FirstSlot) == len(object.slots) {
			identity := ttcsnapshot.MemoryPageIdentity{
				LogicalAllocator: [16]byte(run.Logical.Allocator),
				LogicalSequence:  run.Logical.Sequence*PagesPerChunk + uint64(run.FirstSlot),
				VersionAllocator: [16]byte(run.FirstVersion.Allocator),
				VersionSequence:  run.FirstVersion.Sequence,
				References:       run.References,
			}
			for delta := range run.Pages {
				slotNumber := run.FirstSlot + uint8(delta)
				setBit(&object.mapped, slotNumber)
				object.slots = append(object.slots, importedSlot{identity: identity})
				mappings = append(mappings, importedMapping{resource: resource, index: pageIndex + uint64(delta), object: object, slot: slotNumber})
				identity.LogicalSequence++
				identity.VersionSequence++
			}
			continue
		}
		for delta := uint16(0); delta < run.Pages; delta++ {
			slotNumber := uint8(uint16(run.FirstSlot) + delta)
			identity := ttcsnapshot.MemoryPageIdentity{
				LogicalAllocator: [16]byte(run.Logical.Allocator),
				LogicalSequence:  run.Logical.Sequence*PagesPerChunk + uint64(slotNumber),
				VersionAllocator: [16]byte(run.FirstVersion.Allocator),
				VersionSequence:  run.FirstVersion.Sequence + uint64(delta),
				References:       run.References,
			}
			rank := countBitsBelow(&object.mapped, slotNumber)
			if !hasBit(&object.mapped, slotNumber) {
				setBit(&object.mapped, slotNumber)
				object.slots = slices.Insert(object.slots, rank, importedSlot{identity: identity})
			} else if object.slots[rank].identity != identity {
				return nil, nil, nil, fmt.Errorf("chunk %s slot %d is mapped with conflicting identities %+v and %+v", run.Object, slotNumber, object.slots[rank].identity, identity)
			}
			mappings = append(mappings, importedMapping{resource: resource, index: pageIndex + uint64(delta), object: object, slot: slotNumber})
		}
	}
	slices.SortFunc(objects, func(left, right *importedObject) int { return bytes.Compare(left.id[:], right.id[:]) })

	// A manifest's runs are in resource and offset order, as compaction
	// leaves them; so are the places they map, and a page index mapped twice
	// is mapped by adjacent ones.
	if !sorted {
		slices.SortFunc(mappings, func(left, right importedMapping) int {
			if c := cmp.Compare(left.resource, right.resource); c != 0 {
				return c
			}
			return cmp.Compare(left.index, right.index)
		})
	}
	distinct := mappings[:0]
	for _, mapping := range mappings {
		if len(distinct) != 0 {
			if previous := &distinct[len(distinct)-1]; previous.resource == mapping.resource && previous.index+previous.pages() > mapping.index {
				if previous.object != mapping.object || previous.slot != mapping.slot || previous.index != mapping.index {
					return nil, nil, nil, fmt.Errorf("memory resource maps page index %d twice", mapping.index)
				}
				continue
			}
		}
		distinct = append(distinct, mapping)
	}
	return objects, resources, distinct, nil
}

// plannedTablePartEntries bounds the entries of the tables planned at a time
// for an import, but for a table that has more: 64 tables of base pages, of
// 256 pages each, take 1.7 MB.
const plannedTablePartEntries = 64 * ttcsnapshot.PagesPerMemoryTable

// plannedTablePartsAhead is how many parts of an import's tables are planned
// ahead of the transactions that map them, beside those that a transaction
// maps, as many as one of graphTablesPerTransactionLimit tables of base pages
// takes.
const plannedTablePartsAhead = graphTablesPerTransactionLimit * ttcsnapshot.PagesPerMemoryTable / plannedTablePartEntries

// plannedTables is a part of the tables that map a capture's pages, in root
// and index order, and for each table the chunks, of the new chunks, that no
// earlier table refers to.
type plannedTables struct {
	tables    []ttcsnapshot.NewMemoryTable
	newChunks [][]ttcsnapshot.ObjectID
}

// captureTablePlanner plans the tables that map a capture's pages, once every
// page's location is known, a part at a time. A half of a 2 MiB page is a
// table of its own, given by its first page.
type captureTablePlanner struct {
	resources []*importedResource
	// mappings are in resource and page index order; those from position on
	// are left to plan.
	mappings []importedMapping
	position int
	// fresh has the new chunks that no table planned refers to yet.
	fresh map[ttcsnapshot.ObjectID]bool
}

func newCaptureTablePlanner(resources []*importedResource, mappings []importedMapping, chunks []ttcsnapshot.ObjectID) *captureTablePlanner {
	fresh := make(map[ttcsnapshot.ObjectID]bool, len(chunks))
	for _, chunk := range chunks {
		fresh[chunk] = true
	}
	return &captureTablePlanner{resources: resources, mappings: mappings, fresh: fresh}
}

// tableEnd returns where the mappings of the table whose first is at position
// end: those of a table of base pages are of one resource and one table's
// page indexes.
func (planner *captureTablePlanner) tableEnd(position int) int {
	first := &planner.mappings[position]
	if first.object.huge {
		return position + 1
	}
	table := first.index / ttcsnapshot.PagesPerMemoryTable
	end := position + 1
	for end < len(planner.mappings) {
		mapping := &planner.mappings[end]
		if mapping.object.huge || mapping.resource != first.resource || mapping.index/ttcsnapshot.PagesPerMemoryTable != table {
			break
		}
		end++
	}
	return end
}

// next plans the tables after those planned, as many whole tables as have at
// most entries entries, but at least one; it reports false once every table
// is planned.
func (planner *captureTablePlanner) next(entries int) (plannedTables, bool) {
	if planner.position == len(planner.mappings) {
		return plannedTables{}, false
	}
	// The part's tables are counted first, so that their entries, which they
	// refer to, are allocated at once.
	end, tables, pages, halves := planner.position, 0, 0, 0
	for end < len(planner.mappings) {
		tableEnd := planner.tableEnd(end)
		if tables != 0 && pages+halves+tableEnd-end > entries {
			break
		}
		if planner.mappings[end].object.huge {
			halves++
		} else {
			pages += tableEnd - end
		}
		tables++
		end = tableEnd
	}
	part := plannedTables{
		tables:    make([]ttcsnapshot.NewMemoryTable, 0, tables),
		newChunks: make([][]ttcsnapshot.ObjectID, 0, tables),
	}
	pageEntries := make([]ttcsnapshot.MemoryTableEntry, 0, pages)
	firsts := make([]ttcsnapshot.MemoryTableEntry, 0, halves)
	for position := planner.position; position < end; {
		tableEnd := planner.tableEnd(position)
		first := &planner.mappings[position]
		var newChunks []ttcsnapshot.ObjectID
		for index := position; index < tableEnd; index++ {
			mapping := &planner.mappings[index]
			identity, location := mapping.object.page(mapping.slot)
			if mapping.object.huge {
				firsts = append(firsts, ttcsnapshot.MemoryTableEntry{Location: location, Identity: identity, Huge: true})
			} else {
				pageEntries = append(pageEntries, ttcsnapshot.MemoryTableEntry{Slot: uint8(mapping.index % ttcsnapshot.PagesPerMemoryTable), Location: location, Identity: identity})
			}
			if hasBit(&mapping.object.missing, mapping.slot) && planner.fresh[location.Chunk] {
				newChunks = append(newChunks, location.Chunk)
				delete(planner.fresh, location.Chunk)
			}
		}
		root := planner.resources[first.resource].root
		if first.object.huge {
			part.tables = append(part.tables, ttcsnapshot.NewMemoryTable{Root: root, Index: first.index, Half: &firsts[len(firsts)-1]})
		} else {
			begin := len(pageEntries) - (tableEnd - position)
			part.tables = append(part.tables, ttcsnapshot.NewMemoryTable{
				Root:    root,
				Index:   first.index / ttcsnapshot.PagesPerMemoryTable * ttcsnapshot.PagesPerMemoryTable,
				Entries: pageEntries[begin:len(pageEntries):len(pageEntries)],
			})
		}
		part.newChunks = append(part.newChunks, newChunks)
		position = tableEnd
	}
	planner.position = end
	return part, true
}

// missingPages checks chunk against the manifest and returns the pages of it
// the graph lacks, in slot order, in pages' room.
func (object *importedObject) missingPages(chunk Chunk, pages []Page) ([]Page, error) {
	if chunk.Logical != object.logical {
		return nil, fmt.Errorf("memory chunk %s has logical coordinate %+v, manifest references %+v", object.id, chunk.Logical, object.logical)
	}
	pages = pages[:0]
	var found [slotBitmapBytes]byte
	for _, page := range chunk.Pages {
		// The graph holds the others already, or the manifest does not map
		// them; a source that sends every page sends those too.
		if !hasBit(&object.missing, page.Slot) {
			continue
		}
		if hasBit(&found, page.Slot) {
			return nil, fmt.Errorf("memory chunk %s repeats slot %d", object.id, page.Slot)
		}
		setBit(&found, page.Slot)
		planned, _ := object.page(page.Slot)
		if [16]byte(page.Version.Allocator) != planned.VersionAllocator || page.Version.Sequence != planned.VersionSequence {
			return nil, fmt.Errorf("memory chunk %s slot %d holds version %+v, manifest references another", object.id, page.Slot, page.Version)
		}
		if !page.Zero && len(page.Data) != hostarch.PageSize {
			return nil, fmt.Errorf("memory chunk %s slot %d has %d bytes", object.id, page.Slot, len(page.Data))
		}
		pages = append(pages, page)
	}
	if found != object.missing {
		return nil, fmt.Errorf("memory chunk %s contains %d of the %d pages the graph lacks", object.id, countBits(&found), countBits(&object.missing))
	}
	// They are, as a chunk's encoding holds them.
	if bySlot := func(left, right Page) int { return cmp.Compare(left.Slot, right.Slot) }; !slices.IsSortedFunc(pages, bySlot) {
		slices.SortFunc(pages, bySlot)
	}
	return pages, nil
}

func countBits(bitmap *[slotBitmapBytes]byte) int {
	count := 0
	for _, b := range bitmap {
		count += bits.OnesCount8(b)
	}
	return count
}

// countBitsBelow returns the number of bits set in bitmap before bit.
func countBitsBelow(bitmap *[slotBitmapBytes]byte, bit uint8) int {
	count := 0
	word := int(bit) / 64
	for index := 0; index < word; index++ {
		count += bits.OnesCount64(binary.LittleEndian.Uint64(bitmap[index*8:]))
	}
	return count + bits.OnesCount64(binary.LittleEndian.Uint64(bitmap[word*8:])&(1<<(bit%64)-1))
}

func graphChunkResidencyID(chunk ttcsnapshot.ObjectID) ID {
	var id ID
	copy(id[:8], []byte{'T', 'T', 'C', 'G', 'R', 'A', 'P', 'H'})
	binary.BigEndian.PutUint64(id[8:16], uint64(chunk.Snapshot))
	id[16] = byte(chunk.Kind)
	binary.BigEndian.PutUint64(id[17:25], chunk.Ordinal)
	return id
}

// GraphChunkObject returns the graph memory chunk a Sentry names by id, its
// residency identity.
func GraphChunkObject(id ID) (ttcsnapshot.ObjectID, error) {
	return graphChunkObjectID(id)
}

func graphChunkObjectID(id ID) (ttcsnapshot.ObjectID, error) {
	if !bytes.Equal(id[:8], []byte{'T', 'T', 'C', 'G', 'R', 'A', 'P', 'H'}) {
		return ttcsnapshot.ObjectID{}, errors.New("invalid graph memory residency identity")
	}
	object := ttcsnapshot.ObjectID{
		Snapshot: ttcsnapshot.SnapshotID(binary.BigEndian.Uint64(id[8:16])),
		Kind:     ttcsnapshot.ObjectKind(id[16]),
		Ordinal:  binary.BigEndian.Uint64(id[17:25]),
	}
	if object.Kind != ttcsnapshot.ObjectKindMemoryChunk {
		return ttcsnapshot.ObjectID{}, errors.New("residency identity is not a graph memory chunk")
	}
	if _, err := ttcsnapshot.ParseObjectID(object.String()); err != nil {
		return ttcsnapshot.ObjectID{}, err
	}
	if id[25] != 0 || id[26] != 0 || id[27] != 0 || id[28] != 0 || id[29] != 0 || id[30] != 0 || id[31] != 0 {
		return ttcsnapshot.ObjectID{}, errors.New("graph memory residency identity has trailing data")
	}
	return object, nil
}

// GraphChunkObjects derives the authoritative bulk object map from an
// ephemeral graph manifest. The opaque IDs encode coordinates, not hashes.
func GraphChunkObjects(manifest Manifest) (map[ID]ttcsnapshot.ObjectID, error) {
	result := make(map[ID]ttcsnapshot.ObjectID)
	for _, run := range manifest.Runs {
		object, err := graphChunkObjectID(run.Object)
		if err != nil {
			return nil, err
		}
		result[run.Object] = object
	}
	return result, nil
}

// BuildGraphManifest enumerates graph roots for rehydration. Enumeration is
// intentionally an O(mapped pages) rehydrate operation, but for the halves of
// 2 MiB pages, each enumerated at once; fork and lookup share roots directly
// and never call it. Its manifest is the one CompactBindings makes of the
// roots' pages, built as they are enumerated.
func BuildGraphManifest(graph ttcsnapshot.MemoryCatalog, roots []GraphMemoryRoot) (GraphManifestResult, error) {
	if graph == nil || len(roots) == 0 {
		return GraphManifestResult{}, errors.New("memory graph roots are unavailable")
	}
	// A root's pages are enumerated in index order: with the roots in
	// resource order, they come in the order CompactBindings sorts them in.
	ordered := slices.Clone(roots)
	slices.SortStableFunc(ordered, func(left, right GraphMemoryRoot) int {
		if c := cmp.Compare(left.ResourceID.ContainerName, right.ResourceID.ContainerName); c != 0 {
			return c
		}
		return cmp.Compare(left.ResourceID.Path, right.ResourceID.Path)
	})
	result := GraphManifestResult{Chunks: make(map[ID]ttcsnapshot.ObjectID)}
	chunkResources := make(map[ttcsnapshot.ObjectID]checkpoint.ResourceID)
	var (
		runs []ManifestRun
		// runChunk is the chunk of the last run.
		runChunk ttcsnapshot.ObjectID
	)
	for index, root := range ordered {
		if index != 0 && root.ResourceID == ordered[index-1].ResourceID {
			return GraphManifestResult{}, fmt.Errorf("memory roots %q and %q map one resource %s", ordered[index-1].Name, root.Name, root.ResourceID)
		}
		// A run of the root's resource extends only a run of the same.
		rootRuns := len(runs)
		if err := graph.VisitMemoryPageRuns(root.Root, func(entry *ttcsnapshot.MemoryPageEntry, pages int) error {
			identity := &entry.Identity
			page := pgalloc.LogicalPageID{Allocator: pgalloc.LogicalAllocatorID(identity.LogicalAllocator), Sequence: identity.LogicalSequence}
			version := pgalloc.PageVersionID{Allocator: pgalloc.LogicalAllocatorID(identity.VersionAllocator), Sequence: identity.VersionSequence}
			if identity.References == 0 || version.Allocator == (pgalloc.LogicalAllocatorID{}) {
				return fmt.Errorf("page %d has an incomplete identity", entry.Index)
			}
			oldOffset := entry.Index * hostarch.PageSize
			logical, slot := page.Chunk()
			chunk := entry.Location.Chunk
			if len(runs) > rootRuns && chunk == runChunk {
				run := &runs[len(runs)-1]
				delta := uint64(run.Pages)
				if int(run.Pages)+pages <= PagesPerChunk && run.References == identity.References && run.Logical == logical && run.Huge == entry.Huge &&
					oldOffset == run.OldOffset+delta*hostarch.PageSize &&
					page.Allocator == run.FirstPage.Allocator && page.Sequence == run.FirstPage.Sequence+delta &&
					version.Allocator == run.FirstVersion.Allocator && version.Sequence == run.FirstVersion.Sequence+delta &&
					uint16(slot) == uint16(run.FirstSlot)+run.Pages && uint16(entry.Location.Page) == uint16(run.ObjectPage)+run.Pages {
					run.Pages += uint16(pages)
					return nil
				}
			}
			if previous, ok := chunkResources[chunk]; ok && previous != root.ResourceID {
				return fmt.Errorf("memory chunk %s spans resources %s and %s", chunk, previous, root.ResourceID)
			}
			chunkResources[chunk] = root.ResourceID
			residency := graphChunkResidencyID(chunk)
			result.Chunks[residency] = chunk
			runs = append(runs, ManifestRun{
				ResourceID: root.ResourceID, OldOffset: oldOffset, References: identity.References,
				FirstPage: page, FirstVersion: version, Logical: logical, FirstSlot: slot, Pages: uint16(pages),
				Object: residency, ObjectPage: entry.Location.Page, Huge: entry.Huge,
			})
			runChunk = chunk
			return nil
		}); err != nil {
			return GraphManifestResult{}, fmt.Errorf("enumerating memory root %q: %w", root.Name, err)
		}
	}
	result.Manifest = Manifest{Runs: runs}
	return result, nil
}

// GraphChunkReader exposes graph-native raw 1 MiB chunks in the dense stream
// assigned by InstallManifestSet. It owns data when ownData is true.
type GraphChunkReader struct {
	data   *ttcsnapshot.LocalDataStore
	chunks []ttcsnapshot.ObjectID
	// views holds, for each of chunks, its InstalledChunk.HugeView.
	views   [][]byte
	remote  *ttcsnapshot.ObjectRelayClient
	ownData bool
	fetcher objectFetcher
	mu      sync.RWMutex
	closed  bool
}

// objectFetcher opens immutable objects from data, first fetching those it
// lacks from remote. Readers of one object share one fetch of it, and read
// the bytes fetched while the fetcher installs them in data, where later
// readers find them: an install syncs the object and its name, which takes
// longer than the fetch. Different objects are fetched at once, and up to
// objectFetchInstalls of them installed at once, so that each install's syncs
// overlap the others' rather than waiting for them.
type objectFetcher struct {
	data   *ttcsnapshot.LocalDataStore
	remote *ttcsnapshot.ObjectRelayClient

	mu sync.Mutex
	// fetching holds the fetches under way, and those being installed.
	fetching map[ttcsnapshot.ObjectID]*objectFetch
	// installs counts the fetches under way and their installs. Each fetch
	// holds a slot of slots from before it fetches until its install ends.
	installs sync.WaitGroup
	slots    chan struct{}
	// closed is set by close, after which no fetch starts.
	closed bool
}

// objectFetchInstalls is how many fetched objects an objectFetcher installs,
// and holds the bytes of, at once: enough that a reader that reads objects one
// after another, as fast as the relay serves them, seldom waits for an install
// to end, as an install's syncs take the time of many fetches.
const objectFetchInstalls = 16

// objectFetch is one fetch of an object, which its readers share.
type objectFetch struct {
	// done is closed once the fetch ends, with data the object's contents or
	// err why it failed.
	done chan struct{}
	data []byte
	err  error
}

// objectContents is an object open for reading: its file in the store, or the
// bytes fetched of it.
type objectContents struct {
	file *os.File
	data []byte
}

// ReadAt implements io.ReaderAt.ReadAt.
func (c objectContents) ReadAt(dst []byte, off int64) (int, error) {
	if c.file != nil {
		return c.file.ReadAt(dst, off)
	}
	if off < 0 {
		return 0, errors.New("negative TTC graph object offset")
	}
	if off >= int64(len(c.data)) {
		return 0, io.EOF
	}
	n := copy(dst, c.data[off:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

// Close closes c's file, if it has one.
func (c objectContents) Close() error {
	if c.file == nil {
		return nil
	}
	return c.file.Close()
}

// fetchedObjectInstallLog logs the installs of fetched objects that fail.
var fetchedObjectInstallLog = log.BasicRateLimitedLogger(time.Minute)

func (f *objectFetcher) open(id ttcsnapshot.ObjectID, length int64) (objectContents, error) {
	for {
		file, err := f.data.Open(id, length)
		if err == nil || f.remote == nil || !errors.Is(err, fs.ErrNotExist) {
			return objectContents{file: file}, err
		}
		f.mu.Lock()
		if fetch, ok := f.fetching[id]; ok {
			f.mu.Unlock()
			<-fetch.done
			if fetch.err != nil {
				// Its reader returned the error; try again.
				continue
			}
			return objectContents{data: fetch.data}, nil
		}
		if f.closed {
			f.mu.Unlock()
			return objectContents{}, errors.New("TTC graph object fetcher is closed")
		}
		if f.fetching == nil {
			f.fetching = make(map[ttcsnapshot.ObjectID]*objectFetch)
			f.slots = make(chan struct{}, objectFetchInstalls)
		}
		fetch := &objectFetch{done: make(chan struct{})}
		f.fetching[id] = fetch
		f.installs.Add(1)
		f.mu.Unlock()
		return f.fetch(id, length, fetch)
	}
}

// fetch fetches object id, of length bytes, as fetch, and starts its install.
func (f *objectFetcher) fetch(id ttcsnapshot.ObjectID, length int64, fetch *objectFetch) (objectContents, error) {
	f.slots <- struct{}{}
	fetch.data, fetch.err = f.remote.Fetch(id, uint64(length))
	if fetch.err != nil {
		f.mu.Lock()
		delete(f.fetching, id)
		f.mu.Unlock()
		close(fetch.done)
		<-f.slots
		f.installs.Done()
		return objectContents{}, fetch.err
	}
	close(fetch.done)
	go f.install(id, fetch)
	return objectContents{data: fetch.data}, nil
}

// install installs object id, which fetch fetched, and then ends fetch: the
// object's later readers open it from data, or fetch it again if the install
// failed.
func (f *objectFetcher) install(id ttcsnapshot.ObjectID, fetch *objectFetch) {
	// The node's daemon sweeps the store of the objects its graph does not
	// hold, as it does not hold this one. Install it under the store's fence,
	// so that a sweep does not take the temporary file it is written to. A
	// sweep may take the object after; a reader that finds it gone fetches it
	// again.
	err := f.data.WithGraphMutation(func() error {
		return f.data.Install(id, bytes.NewReader(fetch.data), int64(len(fetch.data)))
	})
	if err != nil {
		fetchedObjectInstallLog.Warningf("Installing fetched TTC graph object %s: %v", id, err)
	}
	f.mu.Lock()
	delete(f.fetching, id)
	f.mu.Unlock()
	<-f.slots
	f.installs.Done()
}

// close refuses later fetches and waits for the fetches and installs under
// way to end.
func (f *objectFetcher) close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.installs.Wait()
}

// NewGraphChunkReader constructs a demand reader without materializing a
// compatibility chunk repository.
func NewGraphChunkReader(data *ttcsnapshot.LocalDataStore, chunkObjects map[ID]ttcsnapshot.ObjectID, installed []InstalledChunk, ownData bool) (*GraphChunkReader, error) {
	return NewGraphChunkReaderWithRelay(data, chunkObjects, installed, nil, ownData)
}

// NewGraphChunkReaderWithRelay constructs a demand reader that populates
// missing immutable chunks through remote. The relay is adopted and closed
// with the reader.
func NewGraphChunkReaderWithRelay(data *ttcsnapshot.LocalDataStore, chunkObjects map[ID]ttcsnapshot.ObjectID, installed []InstalledChunk, remote *ttcsnapshot.ObjectRelayClient, ownData bool) (*GraphChunkReader, error) {
	fail := func(err error) (*GraphChunkReader, error) {
		if remote != nil {
			err = errors.Join(err, remote.Close())
		}
		if ownData && data != nil {
			err = errors.Join(err, data.Close())
		}
		return nil, err
	}
	if data == nil {
		return fail(errors.New("nil TTC graph memory data store"))
	}
	chunks := make([]ttcsnapshot.ObjectID, len(installed))
	views := make([][]byte, len(installed))
	for index, chunk := range installed {
		if chunk.StreamOffset != uint64(index)*pgalloc.SparseChunkBytes || chunk.Target.Length() != pgalloc.SparseChunkBytes ||
			(chunk.HugeView != nil && len(chunk.HugeView) != pgalloc.SparseChunkBytes) {
			return fail(fmt.Errorf("invalid graph installed chunk %d: %+v", index, chunk))
		}
		object, ok := chunkObjects[chunk.Object]
		if !ok || object.Kind != ttcsnapshot.ObjectKindMemoryChunk {
			return fail(fmt.Errorf("graph installed chunk %s has no bulk object", chunk.Object))
		}
		chunks[index] = object
		views[index] = chunk.HugeView
	}
	return &GraphChunkReader{data: data, chunks: chunks, views: views, remote: remote, ownData: ownData, fetcher: objectFetcher{data: data, remote: remote}}, nil
}

// Close prevents future reads and releases a donated data directory.
func (r *GraphChunkReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	// The installs of fetched chunks write to data.
	r.fetcher.close()
	var remoteErr error
	if r.remote != nil {
		remoteErr = r.remote.Close()
	}
	if r.ownData {
		return errors.Join(remoteErr, r.data.Close())
	}
	return remoteErr
}

func (r *GraphChunkReader) openChunk(id ttcsnapshot.ObjectID) (objectContents, error) {
	return r.fetcher.open(id, int64(pgalloc.SparseChunkBytes))
}

// ReadAt reads each touched chunk completely before exposing any of its bytes
// to the asynchronous installer.
func (r *GraphChunkReader) ReadAt(dst []byte, off int64) (int, error) {
	return r.readAt(dst, off, false)
}

// readAt is ReadAt. If zeroed is true, dst maps the pages that it reads into,
// which hold zeroes: the zero pages of the chunks are left unwritten in them,
// and the others of a chunk that has a huge view are written through it.
func (r *GraphChunkReader) readAt(dst []byte, off int64, zeroed bool) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return 0, errors.New("TTC graph memory reader is closed")
	}
	if off < 0 {
		return 0, errors.New("negative TTC graph memory offset")
	}
	total := uint64(len(r.chunks)) * pgalloc.SparseChunkBytes
	if uint64(off) >= total {
		return 0, io.EOF
	}
	written := 0
	for len(dst) != 0 && uint64(off) < total {
		index := int(uint64(off) / pgalloc.SparseChunkBytes)
		within := uint64(off) % pgalloc.SparseChunkBytes
		contents, err := r.openChunk(r.chunks[index])
		if err != nil {
			return written, err
		}
		// The chunk: the bytes fetched of it, or those of its file, read
		// into a buffer of chunkBuffers.
		data := contents.data
		var buffer *[]byte
		if data == nil {
			buffer = chunkBuffers.Get().(*[]byte)
			data = *buffer
			_, readErr := io.ReadFull(contents.file, data)
			closeErr := contents.file.Close()
			if readErr != nil {
				return written, readErr
			}
			if closeErr != nil {
				return written, closeErr
			}
		}
		var n int
		switch view := r.views[index]; {
		case !zeroed:
			n = copy(dst, data[within:])
		case view != nil:
			// dst maps the same pages.
			view = view[within:]
			n = copyNonzeroPages(view[:min(len(view), len(dst))], data[within:], within)
		default:
			n = copyNonzeroPages(dst, data[within:], within)
		}
		if buffer != nil {
			chunkBuffers.Put(buffer)
		}
		written += n
		dst = dst[n:]
		off += int64(n)
	}
	if len(dst) != 0 {
		return written, io.EOF
	}
	return written, nil
}

// chunkBuffers holds buffers of a chunk's size, which reads of chunks from
// their files read them into, copy out of and return.
var chunkBuffers = sync.Pool{New: func() any {
	buffer := make([]byte, pgalloc.SparseChunkBytes)
	return &buffer
}}

// copyNonzeroPages copies src to dst as copy does, but leaves unwritten in
// dst the whole pages of src that are zero; off is where src begins in its
// chunk. It commits the pages of each run that it writes before writing
// them, at once rather than at a fault for each.
func copyNonzeroPages(dst, src []byte, off uint64) int {
	n := min(len(dst), len(src))
	// run is where the run of pages to write that ends at i begins, or -1.
	run := -1
	for i := 0; i < n; {
		end := min(n, i+int(hostarch.PageSize-(off+uint64(i))%hostarch.PageSize))
		if end-i == hostarch.PageSize && bytes.Equal(src[i:end], zeroGraphCapturePage[:]) {
			writeRun(dst[:i], src, run)
			run = -1
		} else if run < 0 {
			run = i
		}
		i = end
	}
	writeRun(dst[:n], src, run)
	return n
}

// writeRun copies src[start:] to dst[start:], as much of it as dst holds,
// committing dst's pages first (see pgalloc.PopulateForWrite). It writes
// nothing if start is negative.
func writeRun(dst, src []byte, start int) {
	if start < 0 {
		return
	}
	populateForWrite(dst[start:])
	copy(dst[start:], src[start:])
}

// populateForWrite is pgalloc.PopulateForWrite, which tests replace.
var populateForWrite = pgalloc.PopulateForWrite

// AsyncReader wraps graph chunks with the same atomic 1 MiB demand geometry
// as the existing sparse loader. It reads into the units that an
// installation allocated for them, which read as zero until loaded (see
// pgalloc.MemoryFile.InstallSparseChunks), and leaves the zero pages of a
// chunk unwritten there: the host allocates none of them then, as it held
// none of those that a process discarded before they were captured, and the
// first page of a unit that the process touched no longer brought back the
// whole unit allocated. A half of a 2 MiB page in a home is written through
// the home's huge view (see InstalledChunk.HugeView), where the host commits
// the page whole, as a huge page, at its first write, if the page holds any
// data: the Sentry's own mapping of the home is advised against huge pages,
// and a write through it would commit a base page there.
func (r *GraphChunkReader) AsyncReader(parallel int) stateio.AsyncReader {
	if parallel <= 0 {
		parallel = 1
	}
	return stateio.NewIOReader(zeroedUnitReader{r}, pgalloc.SparseChunkBytes, 16, parallel)
}

// zeroedUnitReader reads r's chunks into units that read as zero; see
// GraphChunkReader.AsyncReader.
type zeroedUnitReader struct {
	r *GraphChunkReader
}

// ReadAt implements io.ReaderAt.ReadAt.
func (z zeroedUnitReader) ReadAt(dst []byte, off int64) (int, error) {
	return z.r.readAt(dst, off, true)
}

// Close implements io.Closer.Close, which stateio.IOReader.Close calls.
func (z zeroedUnitReader) Close() error {
	return z.r.Close()
}

// RangeLoaded is a no-op: graph roots, rather than per-reader consumption
// files, retain authoritative chunks.
func (*GraphChunkReader) RangeLoaded(uint64, uint64) {}

// ActivateConsumption is a no-op for graph-owned lifetime tracking.
func (*GraphChunkReader) ActivateConsumption([]ID) {}

// AbortConsumption is a no-op for graph-owned lifetime tracking.
func (*GraphChunkReader) AbortConsumption() {}
