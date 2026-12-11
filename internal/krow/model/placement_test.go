package model

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// A template that says nothing about placement must hash as it did before the field existed. If it did
// not, the upgrade adding Placement would mark every CronJob as drifted and re-apply all of them.
func TestATemplateWithoutPlacementHashesAsBefore(t *testing.T) {
	s := valid()
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "placement") {
		t.Fatalf("an empty placement reached the hashed JSON: %s", body)
	}
	before, _ := SpecHash(s)

	s.Placement = PlacementSpec{NodeSelector: []NodeLabel{}, Tolerations: []Toleration{}}
	if after, _ := SpecHash(s); after != before {
		t.Error("empty, non-nil placement lists changed the hash")
	}

	s.Placement.NodeSelector = []NodeLabel{{Key: "kubernetes.io/os", Value: "linux"}}
	if after, _ := SpecHash(s); after == before {
		t.Error("a node selector did not change the hash: editing it would never re-apply the CronJob")
	}
}

func TestAValidPlacementPasses(t *testing.T) {
	s := valid()
	s.Placement = PlacementSpec{
		NodeSelector: []NodeLabel{{Key: "kubernetes.io/os", Value: "linux"}, {Key: "disk", Value: ""}},
		Tolerations: []Toleration{
			{Key: "dedicated", Value: "batch", Effect: TaintNoSchedule},
			{Key: "node.kubernetes.io/unreachable", Operator: TolerationExists, Effect: TaintNoExecute,
				TolerationSeconds: new(int64(30))},
		},
		NodeAffinity: []NodeSelectorRequirement{
			{Key: "kubernetes.io/hostname", Operator: NodeNotIn, Values: []string{"node-1", "node-2"}},
			{Key: "gpu", Operator: NodeDoesNotExist},
			{Key: "cores", Operator: NodeGt, Values: []string{"4"}},
		},
	}
	s.Defaults()
	if err := s.Validate(); err != nil {
		t.Fatalf("valid placement refused: %v", err)
	}
	if s.Placement.Tolerations[0].Operator != TolerationEqual {
		t.Errorf("an empty operator was not spelled out as Equal: %q", s.Placement.Tolerations[0].Operator)
	}
}

func TestAnInvalidPlacementNamesTheField(t *testing.T) {
	for _, tc := range []struct {
		name, field, contains string
		p                     PlacementSpec
	}{
		{"selector key", "placement.nodeSelector[0].key", "not a label key",
			PlacementSpec{NodeSelector: []NodeLabel{{Key: "has space", Value: "x"}}}},
		{"selector prefix", "placement.nodeSelector[0].key", "DNS subdomain",
			PlacementSpec{NodeSelector: []NodeLabel{{Key: "Bad_Prefix/role", Value: "x"}}}},
		{"selector value", "placement.nodeSelector[0].value", "not a label value",
			PlacementSpec{NodeSelector: []NodeLabel{{Key: "role", Value: "-edge"}}}},
		{"selector twice", "placement.nodeSelector[1].key", "already selected",
			PlacementSpec{NodeSelector: []NodeLabel{{Key: "role", Value: "a"}, {Key: "role", Value: "b"}}}},
		{"equal without key", "placement.tolerations[0].key", "only Exists",
			PlacementSpec{Tolerations: []Toleration{{Operator: TolerationEqual, Value: "x"}}}},
		{"exists with value", "placement.tolerations[0].value", "must be empty with Exists",
			PlacementSpec{Tolerations: []Toleration{{Key: "k", Operator: TolerationExists, Value: "x"}}}},
		{"unknown operator", "placement.tolerations[0].operator", "Equal or Exists",
			PlacementSpec{Tolerations: []Toleration{{Key: "k", Operator: "Is"}}}},
		{"unknown effect", "placement.tolerations[0].effect", "NoSchedule",
			PlacementSpec{Tolerations: []Toleration{{Key: "k", Effect: "Never"}}}},
		{"seconds without NoExecute", "placement.tolerations[0].tolerationSeconds", "only to NoExecute",
			PlacementSpec{Tolerations: []Toleration{{Key: "k", Effect: TaintNoSchedule, TolerationSeconds: new(int64(5))}}}},
		{"In without values", "placement.nodeAffinity[0].values", "at least one value",
			PlacementSpec{NodeAffinity: []NodeSelectorRequirement{{Key: "k", Operator: NodeIn}}}},
		{"empty affinity value", "placement.nodeAffinity[0].values", "cannot be empty",
			PlacementSpec{NodeAffinity: []NodeSelectorRequirement{{Key: "k", Operator: NodeIn, Values: []string{""}}}}},
		{"Exists with values", "placement.nodeAffinity[0].values", "must be empty",
			PlacementSpec{NodeAffinity: []NodeSelectorRequirement{{Key: "k", Operator: NodeExists, Values: []string{"x"}}}}},
		{"Gt not an integer", "placement.nodeAffinity[0].values", "not one",
			PlacementSpec{NodeAffinity: []NodeSelectorRequirement{{Key: "k", Operator: NodeGt, Values: []string{"four"}}}}},
		{"unknown affinity operator", "placement.nodeAffinity[0].operator", "must be one of",
			PlacementSpec{NodeAffinity: []NodeSelectorRequirement{{Key: "k", Operator: "Near"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			s.Placement = tc.p
			var ve *ValidationError
			if err := s.Validate(); !errors.As(err, &ve) {
				t.Fatalf("expected a *ValidationError, got %v", err)
			}
			if msg := ve.For(tc.field); !strings.Contains(msg, tc.contains) {
				t.Errorf("on %s want %q, got %q (all: %v)", tc.field, tc.contains, msg, ve.Errors)
			}
		})
	}
}

// The taint is what keeps workloads off the control plane, so tolerating it is refused for every
// author. A selector or an affinity aiming there without the toleration only leaves the pod Pending.
func TestNoTemplateToleratesTheControlPlane(t *testing.T) {
	const cp = "node-role.kubernetes.io/control-plane"
	for _, tc := range []struct {
		name    string
		p       PlacementSpec
		refused bool
	}{
		{"tolerate everything", PlacementSpec{Tolerations: []Toleration{{Operator: TolerationExists}}}, true},
		{"tolerate the control-plane taint", PlacementSpec{Tolerations: []Toleration{
			{Key: cp, Operator: TolerationExists, Effect: TaintNoSchedule}}}, true},
		{"the pre-1.24 name", PlacementSpec{Tolerations: []Toleration{
			{Key: "node-role.kubernetes.io/master", Operator: TolerationExists}}}, true},
		{"another taint", PlacementSpec{Tolerations: []Toleration{{Key: "dedicated", Operator: TolerationExists}}}, false},
		{"select it, no toleration", PlacementSpec{NodeSelector: []NodeLabel{{Key: cp}}}, false},
		{"keep away from it", PlacementSpec{NodeAffinity: []NodeSelectorRequirement{
			{Key: cp, Operator: NodeDoesNotExist}}}, false},
	} {
		s := valid()
		s.Placement = tc.p
		err := s.Validate()
		var ve *ValidationError
		refused := errors.As(err, &ve) && ve.For("placement.tolerations[0].key") != ""
		if refused != tc.refused {
			t.Errorf("%s: refused = %v, want %v (err: %v)", tc.name, refused, tc.refused, err)
		}
		if !tc.refused && err != nil {
			t.Errorf("%s: refused for another reason: %v", tc.name, err)
		}
	}
}

func TestEachPlacementListIsCapped(t *testing.T) {
	s := valid()
	for i := range MaxPlacementRows + 1 {
		s.Placement.Tolerations = append(s.Placement.Tolerations,
			Toleration{Key: "k" + strconv.Itoa(i), Operator: TolerationExists})
	}
	var ve *ValidationError
	if err := s.Validate(); !errors.As(err, &ve) || !strings.Contains(ve.For("placement.tolerations"), "at most") {
		t.Fatalf("%d tolerations accepted: %v", MaxPlacementRows+1, err)
	}
}
