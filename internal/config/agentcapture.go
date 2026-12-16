package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The rules of the agents section's embedded harness files: a harness
// file lives in the kind's own home, never executable, named by kind and agent
// name. A missing file is written, matching bytes are refreshed, and a file a
// person edited is kept.

// agentHashKey is the store_meta row of the capture's hash cache for files
// outside the config root: one absolute harness-file path to the digest, size
// and modification time last seen on disk.
//
// It is only ever a shortcut: an entry that disagrees with the disk costs one
// read and is replaced.
const agentHashKey = "config.agenthash"

// agentsSource labels the write a capture makes, so a revision reads as what happened.
const agentsSource = "agent capture"

// capturedAgents is what one capture read off the disk: the agents items the disk
// describes, the cache that describes how they were read, and whether either moved.
type capturedAgents struct {
	items   map[string]json.RawMessage
	hashes  map[string]agentFileValue
	changed bool
	// read is the stored items the capture was made over.
	read itemList
}

// CaptureAgentFiles reads the harness files of every native agent and stores the
// ones differing from the document. changed is false for the ordinary case of
// nothing edited: an unchanged file costs a stat and a cache hit, no stamp and
// no revision.
//
// It is a person's edit when it fires: an edited definition must reach peers, so
// the write stamps the changed agents items.
func (s *Store) CaptureAgentFiles() (changed bool, err error) {
	if s.files == nil {
		return false, nil
	}
	captured, err := s.captureAgents()
	if err != nil || captured == nil {
		return false, err
	}
	return s.storeCaptured(captured)
}

// storeCaptured is the write half of CaptureAgentFiles. The disk was read outside
// the transaction, so an agent may have been edited or removed in between. Then
// nothing is stored, the hashes neither, and the next capture reads it all again:
// storing would undo the edit or bring the removed agent back.
func (s *Store) storeCaptured(captured *capturedAgents) (changed bool, err error) {
	writer := s.As(agentsSource, "native agent files edited on disk")
	err = writer.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		stored, err := storedAgents(t)
		if err != nil {
			return err
		}
		body := stored
		for _, name := range slices.Sorted(maps.Keys(captured.items)) {
			if !sameValue(stored.get(name), captured.read.get(name)) {
				return nil
			}
			body = body.with(name, captured.items[name])
		}
		encoded, err := json.Marshal(captured.hashes)
		if err != nil {
			return err
		}
		if err := t.MetaPut(agentHashKey, string(encoded)); err != nil {
			return err
		}
		changed = true
		if len(captured.items) == 0 {
			return nil
		}
		// The write goes through record, which is what stamps the items and
		// leaves the revision. Without the stamp a captured edit would lose to
		// any older copy a peer holds.
		return writer.writeRecord(t, before, Agents, joins(Agents, body))
	})
	return changed && err == nil, err
}

// captureAgents is the read half of CaptureAgentFiles: the items the disk describes,
// or nil when the disk describes the document already.
func (s *Store) captureAgents() (*capturedAgents, error) {
	stored, err := s.storedAgentItems()
	if err != nil {
		return nil, err
	}
	cache := s.readAgentHashes()
	captured := &capturedAgents{
		items:  map[string]json.RawMessage{},
		hashes: map[string]agentFileValue{},
		read:   stored,
	}
	for _, it := range stored {
		doc, err := ParseAgentEntryDoc(it.name, it.value)
		if err != nil {
			return nil, err
		}
		if !doc.Native() {
			continue
		}
		changed, err := s.readAgentFiles(doc, cache, captured.hashes)
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		encoded, err := doc.Encode()
		if err != nil {
			return nil, invalidValueOf(err)
		}
		captured.items[it.name] = encoded
	}
	captured.changed = len(captured.items) > 0 || !sameAgentHashes(cache, captured.hashes)
	if !captured.changed {
		return nil, nil
	}
	return captured, nil
}

// readAgentFiles fills doc's files and hashes with what the disk holds for one
// agent, and reports whether the item moved. It stats first, so an unchanged
// definition costs one stat and no read. A gone path records nothing
// rather than failing the walk: a person deleting a definition has made an edit,
// and refusing here would fail export and capture both. Any other read failure
// stays an error, because it says nothing about what the file holds. A
// non-regular file is left out rather than followed.
func (s *Store) readAgentFiles(doc AgentEntryDoc, cache, hashes map[string]agentFileValue) (bool, error) {
	changed := false
	for _, kind := range doc.Kinds() {
		path, err := s.files.AgentFilePath(kind, doc.Entry.Native[kind].Agent)
		if err != nil {
			return false, invalidValueOf(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if seen, ok := cache[path]; ok && seen.matches(info) {
			if _, held := doc.Files[kind]; held {
				hashes[path] = seen
				continue
			}
		}
		contents, err := readLimited(path, MaxAgentFileBytes)
		if err != nil {
			return false, err
		}
		file := AgentFile{Kind: kind, Contents: contents}
		hashes[path] = agentFileValue{
			Hash: file.Hash(), Size: info.Size(), Mod: info.ModTime().UnixNano(),
		}
		if previous, had := doc.Files[kind]; had && bytes.Equal(previous.Contents, contents) {
			continue
		}
		doc.Files[kind] = file
		changed = true
	}
	return changed, nil
}

// storedAgentItems is the stored agents, for a reader that holds no transaction.
func (s *Store) storedAgentItems() (itemList, error) {
	var items itemList
	err := s.db.ReadTx(func(t *db.ReadTx) error {
		var err error
		items, err = storedAgents(t)
		return err
	})
	return items, err
}

// storedAgents reads the agents section as its items; an absent section has none.
func storedAgents(t docReader) (itemList, error) {
	body, ok, err := storedBody(t, Agents)
	if err != nil || !ok {
		return nil, err
	}
	items, err := splits(Agents, body)
	return items, invalidValueOf(err)
}

// applyAgentFiles writes the harness files an arriving agents item carries, keeping
// a file a person edited: only a missing file, or one still holding what the capture
// last recorded, is written. A kind the native map names and the files member does
// not is skipped, so a peer that captured fewer kinds still lands.
//
// It runs inside the applying transaction, so the item and its files land as one
// decision; the item lands in every case, so a peer's other agents travel even when
// this machine keeps one of its own.
func (s *Store) applyAgentFiles(t *db.Tx, name string, body json.RawMessage) error {
	if s.files == nil {
		return nil
	}
	doc, err := ParseAgentEntryDoc(name, body)
	if err != nil {
		return invalidValueOf(err)
	}
	if err := ValidateAgentEntryDoc(doc); err != nil {
		return invalidValueOf(err)
	}
	if !doc.Native() {
		return nil
	}
	cache := s.readAgentHashesIn(t)
	for _, kind := range sortedAgentKinds(doc.Files) {
		file := doc.Files[kind]
		path, err := s.files.AgentFilePath(kind, doc.Entry.Native[kind].Agent)
		if err != nil {
			return err
		}
		current, ok, err := s.files.ReadAgentFile(path)
		if err != nil {
			return err
		}
		if ok {
			if bytes.Equal(current, file.Contents) {
				// Equal bytes are left alone: rewriting a file with itself is churn a
				// re-apply must not cause.
				continue
			}
			// Differing bytes are a peer's update only while the cache still
			// vouches for what is on disk: that is a file this machine has not
			// changed since the capture read it or a write put it there. A
			// cache that disagrees is a hand edit, which is kept -- the item
			// still lands, and `relevo doctor` names this one.
			if !agentFileUnchanged(path, current, cache) {
				continue
			}
		}
		if _, err := s.files.WriteAgentFile(path, file.Contents); err != nil {
			return err
		}
		// What is on disk is now what the item carried, so the cache says so: a
		// file this machine wrote joins the capture that will read it back, and
		// the next arriving copy of it is an update rather than a hand edit.
		cache[path] = agentFileValue{Hash: file.Hash(), Size: int64(len(file.Contents))}
	}
	return s.recordAgentHashes(t, cache)
}

// agentFileUnchanged reports whether the bytes on disk still match the cache for
// path, which makes an arriving copy safe to write; an unvouched entry is a hand edit.
func agentFileUnchanged(path string, current []byte, cache map[string]agentFileValue) bool {
	seen, held := cache[path]
	return held && AgentFile{Contents: current}.Hash() == seen.Hash
}

// readAgentHashes reads the capture's hash cache. An unparsable row is an empty
// cache rather than an error: the cache is only a shortcut, and a miss costs a
// read per file rather than a refusal.
func (s *Store) readAgentHashes() map[string]agentFileValue {
	raw, ok, err := s.db.MetaGet(agentHashKey)
	if err != nil || !ok {
		return map[string]agentFileValue{}
	}
	return decodeAgentHashes(raw)
}

// readAgentHashesIn is readAgentHashes inside a caller's transaction, so an
// apply reads the cache the capture last wrote rather than a second
// connection's view of it.
func (s *Store) readAgentHashesIn(t *db.Tx) map[string]agentFileValue {
	raw, ok, err := t.MetaGet(agentHashKey)
	if err != nil || !ok {
		return map[string]agentFileValue{}
	}
	return decodeAgentHashes(raw)
}

func decodeAgentHashes(raw string) map[string]agentFileValue {
	out := map[string]agentFileValue{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return map[string]agentFileValue{}
	}
	return out
}

// recordAgentHashes stores the cache back, and only when it changed: an apply that
// wrote nothing must leave no trace for the next capture to read as a change.
func (s *Store) recordAgentHashes(t *db.Tx, cache map[string]agentFileValue) error {
	encoded, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	existing, ok, err := t.MetaGet(agentHashKey)
	if err != nil {
		return err
	}
	if ok && sameValue([]byte(existing), encoded) {
		return nil
	}
	return t.MetaPut(agentHashKey, string(encoded))
}

// EditedAgentFile is one harness file on disk that no longer holds what the document
// carries, with the path a person would look at.
type EditedAgentFile struct {
	Path string
	Hash string
}

// CarriedAgentFiles is how many harness files this machine's agents carry and which
// a person edited since, as one call so a caller cannot count one and read the other.
func (s *Store) CarriedAgentFiles() (int, []EditedAgentFile, error) {
	if s.files == nil {
		return 0, nil, nil
	}
	edited, err := s.DriftedAgentFiles()
	if err != nil {
		return 0, nil, err
	}
	return s.carriedAgentCount(), edited, nil
}

// carriedAgentCount is the number of kind-to-file pairs the stored agents
// items carry, which is what the drift report is a fraction of.
func (s *Store) carriedAgentCount() int {
	items, err := s.storedAgentItems()
	if err != nil {
		return 0
	}
	count := 0
	for _, it := range items {
		doc, err := ParseAgentEntryDoc("", it.value)
		if err != nil {
			continue
		}
		count += len(doc.Files)
	}
	return count
}

// DriftedAgentFiles reports the harness files on disk that no longer hold what the
// document carries, for every native agent. A file the document does not carry is not
// drift: it is an unsynced definition.
func (s *Store) DriftedAgentFiles() ([]EditedAgentFile, error) {
	if s.files == nil {
		return nil, nil
	}
	items, err := s.storedAgentItems()
	if err != nil {
		return nil, err
	}
	var out []EditedAgentFile
	for _, it := range items {
		doc, err := ParseAgentEntryDoc(it.name, it.value)
		if err != nil || !doc.Native() {
			continue
		}
		for _, kind := range sortedAgentKinds(doc.Files) {
			path, err := s.files.AgentFilePath(kind, doc.Entry.Native[kind].Agent)
			if err != nil {
				continue
			}
			contents, ok, err := readAgentFileAt(path)
			if err != nil || !ok {
				continue
			}
			held := AgentFile{Kind: kind, Contents: contents}
			if held.Hash() != doc.Files[kind].Hash() {
				out = append(out, EditedAgentFile{Path: path, Hash: held.Hash()})
			}
		}
	}
	return out, nil
}

// readAgentFileAt reads one harness file, reporting ok false when absent or not a
// regular file. An unreadable definition is not reported as edited.
func readAgentFileAt(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := readLimited(path, MaxAgentFileBytes)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func sameAgentHashes(a, b map[string]agentFileValue) bool {
	if len(a) != len(b) {
		return false
	}
	for key, want := range b {
		if got, ok := a[key]; !ok || got != want {
			return false
		}
	}
	return true
}

// readLimited reads at most limit bytes and refuses a file longer than it,
// rather than loading an unbounded file into the document.
func readLimited(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("agents: %s is over the %d byte cap: %w", path, limit, ErrInvalidValue)
	}
	return data, nil
}
