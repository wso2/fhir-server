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

package subscription

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"

	"google.golang.org/protobuf/proto"

	pb "github.com/wso2/fhir-server/internal/subscription/subscriptionpb"
)

const formatVersion = 1

// MarshalProto encodes t in the protobuf wire format.
func MarshalProto(t *Tree) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(toPB(t))
}

// UnmarshalProto decodes a tree written by MarshalProto. Empty input is an
// empty tree.
func UnmarshalProto(resourceType string, b []byte) (*Tree, error) {
	if len(b) == 0 {
		return New(resourceType), nil
	}
	var m pb.SubscriptionTree
	if err := proto.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("decode subscription tree: %w", err)
	}
	return fromPB(&m)
}

// MarshalJSONBase64 encodes t as JSON and then base64, the text alternative
// to MarshalProto. It is kept for the storage benchmark.
func MarshalJSONBase64(t *Tree) (string, error) {
	b, err := json.Marshal(toPB(t))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// UnmarshalJSONBase64 decodes a tree written by MarshalJSONBase64.
func UnmarshalJSONBase64(resourceType, s string) (*Tree, error) {
	if s == "" {
		return New(resourceType), nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("decode subscription tree: %w", err)
	}
	var m pb.SubscriptionTree
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("decode subscription tree: %w", err)
	}
	return fromPB(&m)
}

func toPB(t *Tree) *pb.SubscriptionTree {
	m := &pb.SubscriptionTree{
		FormatVersion: formatVersion,
		ResourceType:  t.ResourceType,
		Root:          nodeToPB(t.Root),
	}
	for _, l := range t.Levels {
		m.Levels = append(m.Levels, &pb.Level{Key: l.Key, Type: l.Type})
	}
	ids := make([]string, 0, len(t.Subs))
	for id := range t.Subs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := t.Subs[id]
		keys := make([]string, 0, len(s.Preds))
		for k := range s.Preds {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		ps := &pb.Subscription{Id: id}
		for _, k := range keys {
			ps.Predicates = append(ps.Predicates, &pb.LevelPredicate{
				LevelKey: k, LevelType: s.Types[k], Predicate: predToPB(s.Preds[k]),
			})
		}
		m.Subscriptions = append(m.Subscriptions, ps)
	}
	return m
}

func nodeToPB(n *Node) *pb.Node {
	if n == nil {
		return nil
	}
	m := &pb.Node{Level: uint32(n.Level), Star: nodeToPB(n.Star), SubscriptionIds: n.Subs}
	if n.Pred != nil {
		m.Predicate = predToPB(*n.Pred)
	}
	keys := make([]string, 0, len(n.Eq))
	for k := range n.Eq {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		m.Children = append(m.Children, nodeToPB(n.Eq[k]))
	}
	for _, c := range n.Scan {
		m.Children = append(m.Children, nodeToPB(c))
	}
	return m
}

func predToPB(p Predicate) *pb.Predicate {
	m := &pb.Predicate{Hashable: p.Hashable}
	for _, t := range p.Terms {
		tm := &pb.Term{Modifier: t.Modifier}
		for _, c := range t.Clauses {
			tm.Clauses = append(tm.Clauses, &pb.Clause{Values: c})
		}
		m.Terms = append(m.Terms, tm)
	}
	return m
}

func fromPB(m *pb.SubscriptionTree) (*Tree, error) {
	if m.FormatVersion != formatVersion {
		return nil, fmt.Errorf("subscription tree format version %d is not supported", m.FormatVersion)
	}
	t := New(m.ResourceType)
	for _, l := range m.Levels {
		t.Levels = append(t.Levels, Level{Key: l.Key, Type: l.Type})
	}
	for _, ps := range m.Subscriptions {
		s := &Sub{ID: ps.Id, Preds: map[string]Predicate{}, Types: map[string]string{}}
		for _, lp := range ps.Predicates {
			s.Preds[lp.LevelKey] = predFromPB(lp.Predicate)
			s.Types[lp.LevelKey] = lp.LevelType
		}
		t.Subs[s.ID] = s
	}
	root, err := nodeFromPB(m.Root)
	if err != nil {
		return nil, err
	}
	t.Root = root
	return t, nil
}

func nodeFromPB(m *pb.Node) (*Node, error) {
	if m == nil {
		return nil, nil
	}
	star, err := nodeFromPB(m.Star)
	if err != nil {
		return nil, err
	}
	n := &Node{Level: int(m.Level), Star: star, Subs: m.SubscriptionIds}
	if m.Predicate != nil {
		p := predFromPB(m.Predicate)
		n.Pred = &p
	}
	for _, cm := range m.Children {
		c, err := nodeFromPB(cm)
		if err != nil {
			return nil, err
		}
		if c == nil || c.Pred == nil {
			return nil, fmt.Errorf("decode subscription tree: child node without a predicate")
		}
		c.key = c.Pred.Key()
		if c.Pred.Hashable {
			if n.Eq == nil {
				n.Eq = map[string]*Node{}
			}
			n.Eq[c.Pred.Key()] = c
		} else {
			n.Scan = append(n.Scan, c)
		}
	}
	return n, nil
}

func predFromPB(m *pb.Predicate) Predicate {
	p := Predicate{Hashable: m.Hashable}
	for _, tm := range m.Terms {
		t := Term{Modifier: tm.Modifier}
		for _, c := range tm.Clauses {
			t.Clauses = append(t.Clauses, c.Values)
		}
		p.Terms = append(p.Terms, t)
	}
	return p
}
