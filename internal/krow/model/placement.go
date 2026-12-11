package model

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// PlacementSpec says which nodes a job's pod may land on. It is the per-template half of what AWX
// called a container group's pod_spec_override: the case that needed it was a playbook rebooting
// cluster nodes, whose own pod must not run on the node it is about to reboot.
//
// Every field is a pod spec field, copied as is. Kubernetes enforces all of it — the scheduler places
// the pod, krow never looks at a node — so it passes the gate: switched off, krow changes nothing
// about where an already-emitted job runs.
//
// A subset, deliberately. Node selection by label, tolerations, and one required node-affinity term
// cover "run there", "may run on a tainted node" and "never run there". Preferred affinity, pod
// affinity and topology spread are left out until a job needs them: each is a field the form has to
// explain and the emitter has to get right, and none of them was asked for.
//
// Lists rather than maps, for the spec hash: see SpecHash.
type PlacementSpec struct {
	// NodeSelector is pod.spec.nodeSelector: the pod runs only on a node carrying every label.
	NodeSelector []NodeLabel `json:"nodeSelector,omitempty"` // +listMapKey=key

	// Tolerations is pod.spec.tolerations: which taints the pod accepts.
	Tolerations []Toleration `json:"tolerations,omitempty"`

	// NodeAffinity is the one term of requiredDuringSchedulingIgnoredDuringExecution. Its expressions
	// are ANDed. One term only: several terms are ORed by Kubernetes, which no one has needed and which
	// a form of rows cannot show without a grouping the rest of the form does not have.
	NodeAffinity []NodeSelectorRequirement `json:"nodeAffinity,omitempty"`
}

// NodeLabel is one nodeSelector entry.
type NodeLabel struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Toleration is a corev1.Toleration, without importing it: this package is stdlib-only.
type Toleration struct {
	Key      string `json:"key,omitempty"`
	Operator string `json:"operator,omitempty"` // Equal (the default) or Exists
	Value    string `json:"value,omitempty"`
	Effect   string `json:"effect,omitempty"` // "" (every effect), NoSchedule, PreferNoSchedule, NoExecute
	// TolerationSeconds bounds how long a NoExecute taint is tolerated. Nil means for ever.
	TolerationSeconds *int64 `json:"tolerationSeconds,omitempty"`
}

// NodeSelectorRequirement is a corev1.NodeSelectorRequirement.
type NodeSelectorRequirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"` // In, NotIn, Exists, DoesNotExist, Gt, Lt
	Values   []string `json:"values,omitempty"`
}

const (
	TolerationEqual  = "Equal"
	TolerationExists = "Exists"

	TaintNoSchedule       = "NoSchedule"
	TaintPreferNoSchedule = "PreferNoSchedule"
	TaintNoExecute        = "NoExecute"

	NodeIn           = "In"
	NodeNotIn        = "NotIn"
	NodeExists       = "Exists"
	NodeDoesNotExist = "DoesNotExist"
	NodeGt           = "Gt"
	NodeLt           = "Lt"
)

// TolerationOperators, TaintEffects and NodeOperators are the closed sets, in the order the form offers
// them. The store's CHECK constraints spell the same sets.
var (
	TolerationOperators = []string{TolerationEqual, TolerationExists}
	TaintEffects        = []string{"", TaintNoSchedule, TaintPreferNoSchedule, TaintNoExecute}
	NodeOperators       = []string{NodeIn, NodeNotIn, NodeExists, NodeDoesNotExist, NodeGt, NodeLt}
)

// The Kubernetes label grammar (apimachinery's IsQualifiedName and IsValidLabelValue), restated
// because this package imports nothing outside the standard library. A key is an optional DNS
// subdomain prefix of at most 253 characters, a slash, and a name of at most 63; a value is at most 63.
var (
	labelName   = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)
	labelPrefix = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	labelValue  = regexp.MustCompile(`^([A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$`)
)

// controlPlaneLabels are the taints kubeadm (and kind, k3s, RKE2...) put on control-plane nodes. `master` is the name before Kubernetes 1.24 and still on old clusters.
var controlPlaneLabels = []string{
	"node-role.kubernetes.io/control-plane",
	"node-role.kubernetes.io/master",
}

// IsZero reports a template that says nothing about placement: the scheduler's own choice.
func (p PlacementSpec) IsZero() bool {
	return len(p.NodeSelector) == 0 && len(p.Tolerations) == 0 && len(p.NodeAffinity) == 0
}

// MaxPlacementRows caps each of the three lists. Sixteen selectors, tolerations or affinity
// expressions is already far past anything a job has needed; the cap keeps a form that posts rows from
// growing a pod spec without bound.
const MaxPlacementRows = 16

// toleratesControlPlane reports a toleration that lets the pod onto a control-plane node: one that
// tolerates every taint (empty key with Exists), or one naming the control-plane taint.
//
// Only a toleration, because the taint is what keeps workloads off those nodes. A selector or an
// affinity aiming at the control plane without it leaves the pod Pending — visible and harmless — so
// it is not refused. A control-plane node runs the apiserver and etcd: arbitrary template code there
// is a step towards the cluster that no krow role was meant to grant, so this is refused for every
// author, with no instance switch to lift it until somebody needs one.
func toleratesControlPlane(t Toleration) bool {
	if t.Key == "" && t.Operator == TolerationExists {
		return true
	}
	for _, l := range controlPlaneLabels {
		if t.Key == l {
			return true
		}
	}
	return false
}

// checkLabelKey returns what is wrong with a label key, or "".
func checkLabelKey(key string) string {
	if key == "" {
		return "required"
	}
	prefix, name, found := strings.Cut(key, "/")
	if !found {
		name, prefix = prefix, ""
	} else if prefix == "" || len(prefix) > 253 || !labelPrefix.MatchString(prefix) {
		return fmt.Sprintf("%q: the part before / must be a lowercase DNS subdomain", key)
	}
	if strings.Contains(name, "/") || len(name) > 63 || !labelName.MatchString(name) {
		return fmt.Sprintf("%q is not a label key: at most 63 letters, digits, '-', '_' or '.', "+
			"starting and ending with a letter or digit, after an optional prefix/", key)
	}
	return ""
}

func checkLabelValue(val string) string {
	if len(val) > 63 || !labelValue.MatchString(val) {
		return fmt.Sprintf("%q is not a label value: at most 63 letters, digits, '-', '_' or '.', "+
			"starting and ending with a letter or digit", val)
	}
	return ""
}

func (s *DefinitionSpec) validatePlacement(v *ValidationError) {
	p := s.Placement
	for field, n := range map[string]int{
		"placement.nodeSelector": len(p.NodeSelector),
		"placement.tolerations":  len(p.Tolerations),
		"placement.nodeAffinity": len(p.NodeAffinity),
	} {
		if n > MaxPlacementRows {
			v.add(field, "at most %d entries, not %d", MaxPlacementRows, n)
		}
	}
	seen := map[string]bool{}
	for i, l := range p.NodeSelector {
		f := fmt.Sprintf("placement.nodeSelector[%d]", i)
		if msg := checkLabelKey(l.Key); msg != "" {
			v.add(f+".key", "%s", msg)
		} else if seen[l.Key] {
			// A map in the pod spec: a second entry would silently replace the first.
			v.add(f+".key", "%q is already selected above", l.Key)
		}
		seen[l.Key] = true
		if msg := checkLabelValue(l.Value); msg != "" {
			v.add(f+".value", "%s", msg)
		}
	}

	for i, t := range p.Tolerations {
		f := fmt.Sprintf("placement.tolerations[%d]", i)
		if toleratesControlPlane(t) {
			if t.Key == "" {
				v.add(f+".key", "required: an empty key with Exists tolerates every taint, the control plane's included")
			} else {
				v.add(f+".key", "%q is the control plane's taint: templates do not run there", t.Key)
			}
		}
		switch t.Operator {
		case TolerationEqual, "":
			if t.Key == "" {
				v.add(f+".key", "required with Equal: only Exists may leave the key empty")
			}
			if msg := checkLabelValue(t.Value); msg != "" {
				v.add(f+".value", "%s", msg)
			}
		case TolerationExists:
			if t.Value != "" {
				v.add(f+".value", "must be empty with Exists: it matches the key whatever its value")
			}
		default:
			v.add(f+".operator", "must be Equal or Exists, not %q", t.Operator)
		}
		if t.Key != "" {
			if msg := checkLabelKey(t.Key); msg != "" {
				v.add(f+".key", "%s", msg)
			}
		}
		switch t.Effect {
		case "", TaintNoSchedule, TaintPreferNoSchedule, TaintNoExecute:
		default:
			v.add(f+".effect", "must be NoSchedule, PreferNoSchedule, NoExecute or empty for every effect, not %q",
				t.Effect)
		}
		if t.TolerationSeconds != nil {
			if t.Effect != TaintNoExecute {
				// The apiserver accepts it and the kubelet ignores it: a bound that bounds nothing.
				v.add(f+".tolerationSeconds", "applies only to NoExecute")
			} else if *t.TolerationSeconds < 0 {
				v.add(f+".tolerationSeconds", "must be zero or more")
			}
		}
	}

	for i, r := range p.NodeAffinity {
		f := fmt.Sprintf("placement.nodeAffinity[%d]", i)
		if msg := checkLabelKey(r.Key); msg != "" {
			v.add(f+".key", "%s", msg)
		}
		switch r.Operator {
		case NodeIn, NodeNotIn:
			if len(r.Values) == 0 {
				v.add(f+".values", "%s needs at least one value", r.Operator)
			}
			for _, val := range r.Values {
				if val == "" {
					// Stored joined by newlines: an empty value would not survive the round trip.
					v.add(f+".values", "a value cannot be empty")
				} else if msg := checkLabelValue(val); msg != "" {
					v.add(f+".values", "%s", msg)
				}
			}
		case NodeExists, NodeDoesNotExist:
			if len(r.Values) != 0 {
				v.add(f+".values", "must be empty with %s", r.Operator)
			}
		case NodeGt, NodeLt:
			if len(r.Values) != 1 {
				v.add(f+".values", "%s takes exactly one value", r.Operator)
			} else if _, err := strconv.ParseInt(r.Values[0], 10, 64); err != nil {
				v.add(f+".values", "%s compares integers: %q is not one", r.Operator, r.Values[0])
			}
		default:
			v.add(f+".operator", "must be one of %s, not %q", strings.Join(NodeOperators, ", "), r.Operator)
		}
	}
}
