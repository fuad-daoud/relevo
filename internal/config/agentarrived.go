package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The harness files of agents that another machine sent. The transaction that stores such
// an agent only notes its name, because no file may be written inside one. Whoever
// committed it renders the agent then, and after a kill in between the next start does.

// arrivedAgentsKey is the store_meta row with the agents whose files are still to be
// written: a JSON list of names.
const arrivedAgentsKey = "config.agents.arrived"

func arrivedAgents(t metaReader) ([]string, error) {
	text, ok, err := t.MetaGet(arrivedAgentsKey)
	if err != nil || !ok {
		return nil, err
	}
	var names []string
	if json.Unmarshal([]byte(text), &names) != nil {
		return nil, nil // the files then stay as they are, which doctor reports
	}
	return names, nil
}

func noteArrivedAgent(t *db.Tx, name string) error {
	names, err := arrivedAgents(t)
	if err != nil || slices.Contains(names, name) {
		return err
	}
	return t.MetaPut(arrivedAgentsKey, string(mustJSON(append(names, name))))
}

// RenderArrived writes the harness files of the agents that arrived. One with a source has
// no files of its own, and render makes them from it.
//
// A file that a person wrote or edited here is kept, and so is whatever else is at the path
// of a definition and is no regular file. kept names them. An agent that could not be
// written for another reason stays to be rendered, and the others are written all the same.
func (s *Store) RenderArrived(render func(agent string) error) (kept []string, err error) {
	if s.files == nil {
		return nil, nil
	}
	names, err := arrivedAgents(s.db)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	items, err := s.storedAgentItems()
	if err != nil {
		return nil, err
	}
	var failed error
	cache := s.readAgentHashes()
	was, done := maps.Clone(cache), map[string]json.RawMessage{}
	for _, name := range names {
		value := items.get(name)
		left, err := s.renderArrivedAgent(name, value, cache, render)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		kept, done[name] = append(kept, left...), value
	}
	return kept, errors.Join(failed, s.arrivedRendered(done, was, cache))
}

func (s *Store) renderArrivedAgent(name string, value json.RawMessage, cache map[string]agentFileValue, render func(string) error) ([]string, error) {
	if value == nil {
		return nil, nil // removed since
	}
	doc, err := ParseAgentEntryDoc(name, value)
	if err == nil {
		err = ValidateAgentEntryDoc(doc)
	}
	if err != nil {
		return nil, invalidValueOf(err)
	}
	if !doc.Native() {
		return nil, render(name)
	}
	var kept []string
	for _, kind := range sortedAgentKinds(doc.Files) {
		path, err := s.files.AgentFilePath(kind, doc.Entry.Native[kind].Agent)
		if err != nil {
			return nil, err
		}
		written, err := s.writeArrivedFile(path, doc.Files[kind], cache)
		if err != nil && !errors.Is(err, ErrAgentPath) {
			return nil, err
		}
		if !written {
			kept = append(kept, path)
		}
	}
	return kept, nil
}

// writeArrivedFile puts an arriving definition at path, unless a person's is there: one that
// is not what the cache last saw relevo write or read there.
func (s *Store) writeArrivedFile(path string, file AgentFile, cache map[string]agentFileValue) (written bool, err error) {
	current, ok, err := s.files.ReadAgentFile(path)
	if err != nil {
		return false, err
	}
	if ok && !bytes.Equal(current, file.Contents) {
		if !agentFileUnchanged(path, current, cache) {
			held := agentFileValue{Hash: AgentFile{Contents: current}.Hash(), Size: int64(len(current)), Kept: true}
			if info, err := os.Lstat(path); err == nil {
				held.Mod = info.ModTime().UnixNano()
			}
			cache[path] = held
			return false, nil
		}
		ok = false
	}
	if !ok {
		if _, err := s.files.WriteAgentFile(path, file.Contents); err != nil {
			return false, err
		}
	}
	// What is on disk is what the item carried, so the next arriving copy is an update and
	// not the replacement of a hand edit.
	cache[path] = agentFileValue{Hash: file.Hash(), Size: int64(len(file.Contents))}
	return true, nil
}

// agentFileUnchanged reports whether the bytes on disk still match the cache for
// path, which makes an arriving copy safe to write; an unvouched entry is a hand edit.
func agentFileUnchanged(path string, current []byte, cache map[string]agentFileValue) bool {
	seen, held := cache[path]
	return held && !seen.Kept && AgentFile{Contents: current}.Hash() == seen.Hash
}

// arrivedRendered takes the agents that were rendered off the list, except one that arrived
// again since it was read, and keeps what the cache learned.
func (s *Store) arrivedRendered(done map[string]json.RawMessage, was, cache map[string]agentFileValue) error {
	return s.db.Tx(func(t *db.Tx) error {
		stored, err := storedAgents(t)
		if err != nil {
			return err
		}
		names, err := arrivedAgents(t)
		if err != nil {
			return err
		}
		names = slices.DeleteFunc(names, func(name string) bool {
			value, ok := done[name]
			return ok && string(stored.get(name)) == string(value)
		})
		now := s.readAgentHashesIn(t)
		for path, seen := range cache {
			if was[path] != seen {
				now[path] = seen
			}
		}
		if err := t.MetaPut(arrivedAgentsKey, string(mustJSON(append([]string{}, names...)))); err != nil {
			return err
		}
		return t.MetaPut(agentHashKey, string(mustJSON(now)))
	})
}

// keepHashes carries what the cache knows of an agent's files into the next cache, for an
// agent whose files were not read.
func (s *Store) keepHashes(doc AgentEntryDoc, cache, hashes map[string]agentFileValue) error {
	for _, kind := range doc.Kinds() {
		path, err := s.files.AgentFilePath(kind, doc.Entry.Native[kind].Agent)
		if err != nil {
			return invalidValueOf(err)
		}
		if seen, ok := cache[path]; ok {
			hashes[path] = seen
		}
	}
	return nil
}
