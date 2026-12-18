// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

// Package subscription implements the matching tree of Aguilera et al. (PODC '99), with * chains collapsed as in its Section 5.
package subscription

import (
	"sort"
)

// Level is one search parameter of the tree, in matching order.
type Level struct {
	Key  string
	Type string
}

// Sub keeps a subscription's predicates so the tree can be rebuilt when the level order changes.
type Sub struct {
	ID    string
	Preds map[string]Predicate
	Types map[string]string
}

// Node tests Tree.Levels[Level]; Level == len(Levels) is a leaf, and Pred is nil for root and * children.
type Node struct {
	Level int
	Pred  *Predicate
	Eq    map[string]*Node // hashable predicate children, by Predicate.EqKey
	Scan  []*Node          // non-hashable predicate children, sorted by key
	Star  *Node
	Subs  []string // leaf only, sorted

	key string // Pred.Key() as last stored in a Scan; orders Scan even after unlabel
}

// Tree is the matching tree of one tenant and resource type.
type Tree struct {
	ResourceType string
	Levels       []Level
	Root         *Node
	Subs         map[string]*Sub
}

// New returns an empty tree for resourceType.
func New(resourceType string) *Tree {
	return &Tree{ResourceType: resourceType, Subs: map[string]*Sub{}}
}

// Put adds or replaces subscription id with criteria c.
func (t *Tree) Put(id string, c Criteria) {
	if _, ok := t.Subs[id]; ok {
		t.Remove(id)
	}
	s := &Sub{ID: id, Preds: c.Preds, Types: c.Types}
	t.Subs[id] = s
	if !t.relevel() {
		t.Root = unlabel(t.insert(t.Root, 0, s))
	}
}

// Remove drops subscription id from the tree. It reports whether it was there.
func (t *Tree) Remove(id string) bool {
	s, ok := t.Subs[id]
	if !ok {
		return false
	}
	t.Root = unlabel(t.remove(t.Root, 0, s))
	delete(t.Subs, id)
	t.relevel()
	return true
}

// Order sorts levels by type rank, then fewest distinct predicates, then key.
func (t *Tree) Order() []Level {
	distinct := map[string]map[string]struct{}{}
	types := map[string]string{}
	for _, s := range t.Subs {
		for k, p := range s.Preds {
			if distinct[k] == nil {
				distinct[k] = map[string]struct{}{}
			}
			distinct[k][p.EqKey(k, s.Types[k])] = struct{}{}
			types[k] = s.Types[k]
		}
	}
	levels := make([]Level, 0, len(distinct))
	for k := range distinct {
		levels = append(levels, Level{Key: k, Type: types[k]})
	}
	sort.Slice(levels, func(i, j int) bool {
		a, b := levels[i], levels[j]
		if ra, rb := typeRank(a.Type), typeRank(b.Type); ra != rb {
			return ra < rb
		}
		if da, db := len(distinct[a.Key]), len(distinct[b.Key]); da != db {
			return da < db
		}
		return a.Key < b.Key
	})
	return levels
}

// relevel renumbers nodes when kept levels stay in order, else rebuilds; it reports whether it rebuilt.
func (t *Tree) relevel() bool {
	want := t.Order()
	if sameKeys(t.Levels, want) {
		return false
	}
	newIdx := make(map[string]int, len(want))
	for i, l := range want {
		newIdx[l.Key] = i
	}
	last := -1
	compatible := true
	for _, l := range t.Levels {
		i, ok := newIdx[l.Key]
		if !ok {
			continue
		}
		if i < last {
			compatible = false
			break
		}
		last = i
	}
	if !compatible {
		t.Levels = want
		t.rebuild()
		return true
	}
	remap := make([]int, len(t.Levels)+1)
	for i, l := range t.Levels {
		if j, ok := newIdx[l.Key]; ok {
			remap[i] = j
		} else {
			remap[i] = -1 // no node tests a level no subscription uses
		}
	}
	remap[len(t.Levels)] = len(want)
	renumber(t.Root, remap)
	t.Levels = want
	return false
}

// rebuild inserts every subscription in id order so the result is deterministic.
func (t *Tree) rebuild() {
	t.Root = nil
	ids := make([]string, 0, len(t.Subs))
	for id := range t.Subs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t.Root = unlabel(t.insert(t.Root, 0, t.Subs[id]))
	}
}

// next returns the first level at or after from that s constrains, or len(Levels).
func (t *Tree) next(s *Sub, from int) int {
	for i := from; i < len(t.Levels); i++ {
		if _, ok := s.Preds[t.Levels[i].Key]; ok {
			return i
		}
	}
	return len(t.Levels)
}

// insert routes s below n starting at level from and returns the node for the parent slot.
func (t *Tree) insert(n *Node, from int, s *Sub) *Node {
	k := t.next(s, from)
	leaf := len(t.Levels)
	if n == nil {
		if k == leaf {
			return &Node{Level: leaf, Subs: []string{s.ID}}
		}
		x := &Node{Level: k}
		level := t.Levels[k]
		p := s.Preds[level.Key]
		x.setChild(level, p, t.insert(nil, k+1, s))
		return x
	}
	switch {
	case n.Level == k:
		if k == leaf {
			n.Subs = insertSorted(n.Subs, s.ID)
			return n
		}
		level := t.Levels[k]
		p := s.Preds[level.Key]
		n.setChild(level, p, t.insert(n.child(level, p), k+1, s))
		return n
	case n.Level < k:
		// s does not constrain n's level, so it follows the * edge.
		n.Star = unlabel(t.insert(n.Star, n.Level+1, s))
		return n
	default:
		// The * chain skipped level k but s constrains it, so splice in a node for k.
		x := &Node{Level: k, Star: unlabel(n)}
		level := t.Levels[k]
		p := s.Preds[level.Key]
		x.setChild(level, p, t.insert(nil, k+1, s))
		return x
	}
}

// remove deletes s below n and re-collapses any node left with only a * edge.
func (t *Tree) remove(n *Node, from int, s *Sub) *Node {
	if n == nil {
		return nil
	}
	k := t.next(s, from)
	leaf := len(t.Levels)
	switch {
	case n.Level == k && k == leaf:
		n.Subs = removeSorted(n.Subs, s.ID)
		if len(n.Subs) == 0 {
			return nil
		}
		return n
	case n.Level == k:
		level := t.Levels[k]
		p := s.Preds[level.Key]
		n.setChild(level, p, t.remove(n.child(level, p), k+1, s))
	case n.Level < k:
		n.Star = unlabel(t.remove(n.Star, n.Level+1, s))
	default:
		return n
	}
	if len(n.Eq) == 0 && len(n.Scan) == 0 {
		return n.Star
	}
	return n
}

func (n *Node) child(level Level, p Predicate) *Node {
	if p.Hashable {
		return n.Eq[p.EqKey(level.Key, level.Type)]
	}
	key := p.Key()
	i := sort.Search(len(n.Scan), func(i int) bool { return n.Scan[i].key >= key })
	if i < len(n.Scan) && n.Scan[i].key == key {
		return n.Scan[i]
	}
	return nil
}

// setChild stores c under p, or removes the child when c is nil.
func (n *Node) setChild(level Level, p Predicate, c *Node) {
	key := p.Key()
	if p.Hashable {
		key = p.EqKey(level.Key, level.Type)
	}
	if c != nil {
		pc := p
		c.Pred = &pc
		c.key = key
	}
	if p.Hashable {
		if c == nil {
			delete(n.Eq, key)
			return
		}
		if n.Eq == nil {
			n.Eq = map[string]*Node{}
		}
		n.Eq[key] = c
		return
	}
	i := sort.Search(len(n.Scan), func(i int) bool { return n.Scan[i].key >= key })
	found := i < len(n.Scan) && n.Scan[i].key == key
	switch {
	case c == nil && found:
		n.Scan = append(n.Scan[:i], n.Scan[i+1:]...)
	case c == nil:
	case found:
		n.Scan[i] = c
	default:
		n.Scan = append(n.Scan, nil)
		copy(n.Scan[i+1:], n.Scan[i:])
		n.Scan[i] = c
	}
}

// unlabel clears the predicate of a node moved into a * or root slot.
func unlabel(n *Node) *Node {
	if n != nil {
		n.Pred = nil
	}
	return n
}

func renumber(n *Node, remap []int) {
	if n == nil {
		return
	}
	n.Level = remap[n.Level]
	for _, c := range n.Eq {
		renumber(c, remap)
	}
	for _, c := range n.Scan {
		renumber(c, remap)
	}
	renumber(n.Star, remap)
}

func sameKeys(a, b []Level) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key {
			return false
		}
	}
	return true
}

func insertSorted(s []string, v string) []string {
	i := sort.SearchStrings(s, v)
	if i < len(s) && s[i] == v {
		return s
	}
	s = append(s, "")
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

func removeSorted(s []string, v string) []string {
	i := sort.SearchStrings(s, v)
	if i < len(s) && s[i] == v {
		return append(s[:i], s[i+1:]...)
	}
	return s
}
