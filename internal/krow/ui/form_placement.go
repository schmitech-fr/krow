package ui

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"krow/internal/krow/model"
)

// The form's half of model.PlacementSpec: three lists of repeatable rows.
//
// In its own file so the three hooks in form.go (FormOf, DecodeForm, Spec) are one line each, and the
// rows can move to another template without carrying form.go along.
//
// The rows follow the rule in docs/GOTCHAS.md: every row posts every column — a select always
// submits, the text inputs are never disabled — and a row whose typed columns are all blank is a
// deleted row. Positional pairing then cannot shift a value onto the wrong row.

// SelectorRow is one nodeSelector entry, as typed.
type SelectorRow struct {
	Key, Value string
}

// TolerationRow is one toleration. Seconds is text, empty for "for ever".
type TolerationRow struct {
	Key, Operator, Value, Effect, Seconds string
}

// AffinityRow is one required node-affinity expression. Values is comma-separated, the way choice
// options are typed.
type AffinityRow struct {
	Key, Operator, Values string
}

func placementRows(f *Form, p model.PlacementSpec) {
	for _, l := range p.NodeSelector {
		f.Selectors = append(f.Selectors, SelectorRow{Key: l.Key, Value: l.Value})
	}
	for _, t := range p.Tolerations {
		row := TolerationRow{Key: t.Key, Operator: t.Operator, Value: t.Value, Effect: t.Effect}
		if t.TolerationSeconds != nil {
			row.Seconds = strconv.FormatInt(*t.TolerationSeconds, 10)
		}
		f.Tolerations = append(f.Tolerations, row)
	}
	for _, r := range p.NodeAffinity {
		f.Affinities = append(f.Affinities, AffinityRow{Key: r.Key, Operator: r.Operator,
			Values: strings.Join(r.Values, ", ")})
	}
}

func decodePlacement(f *Form, v url.Values) {
	keys, values := v["placement.selector.key"], v["placement.selector.value"]
	for i := range keys {
		row := SelectorRow{Key: strings.TrimSpace(keys[i]), Value: strings.TrimSpace(at(values, i))}
		if row.Key == "" && row.Value == "" {
			continue
		}
		f.Selectors = append(f.Selectors, row)
	}
	tKeys, tOps, tValues := v["placement.toleration.key"], v["placement.toleration.operator"], v["placement.toleration.value"]
	tEffects, tSeconds := v["placement.toleration.effect"], v["placement.toleration.seconds"]
	for i := range tKeys {
		row := TolerationRow{
			Key:      strings.TrimSpace(tKeys[i]),
			Operator: at(tOps, i),
			Value:    strings.TrimSpace(at(tValues, i)),
			Effect:   at(tEffects, i),
			Seconds:  strings.TrimSpace(at(tSeconds, i)),
		}
		// Operator and effect are selects and always submit, so they cannot tell a blank row from a
		// filled one. Exists with every effect and no key is the one row made of selects alone, and it
		// is "tolerate everything" — kept, so Validate refuses it by name rather than it vanishing.
		if row.Key == "" && row.Value == "" && row.Seconds == "" && row.Operator != model.TolerationExists {
			continue
		}
		f.Tolerations = append(f.Tolerations, row)
	}
	aKeys, aOps, aValues := v["placement.affinity.key"], v["placement.affinity.operator"], v["placement.affinity.values"]
	for i := range aKeys {
		row := AffinityRow{Key: strings.TrimSpace(aKeys[i]), Operator: at(aOps, i), Values: strings.TrimSpace(at(aValues, i))}
		if row.Key == "" && row.Values == "" {
			continue
		}
		f.Affinities = append(f.Affinities, row)
	}
}

// placementSpec turns the rows into the model. Every kept row reaches Validate, which names what is
// wrong with it; the only check here is the one Validate cannot make, a number that is not one.
func placementSpec(f Form, v *model.ValidationError) model.PlacementSpec {
	var p model.PlacementSpec
	for _, r := range f.Selectors {
		p.NodeSelector = append(p.NodeSelector, model.NodeLabel{Key: r.Key, Value: r.Value})
	}
	for i, r := range f.Tolerations {
		t := model.Toleration{Key: r.Key, Operator: r.Operator, Value: r.Value, Effect: r.Effect}
		if r.Seconds != "" {
			n, err := strconv.ParseInt(r.Seconds, 10, 64)
			if err != nil {
				v.Errors = append(v.Errors, model.FieldError{
					Field:   fmt.Sprintf("placement.tolerations[%d].tolerationSeconds", i),
					Message: fmt.Sprintf("%q is not a whole number", r.Seconds),
				})
			} else {
				t.TolerationSeconds = &n
			}
		}
		p.Tolerations = append(p.Tolerations, t)
	}
	for _, r := range f.Affinities {
		p.NodeAffinity = append(p.NodeAffinity, model.NodeSelectorRequirement{
			Key: r.Key, Operator: r.Operator, Values: splitList(r.Values),
		})
	}
	return p
}

// PlacementRowErr is every message about one row, for the line under it. The rows are not skipped
// between decode and Spec, so row i on the screen is entry i in the validated spec.
func (f Form) PlacementRowErr(list string, i int) string {
	if f.Errors == nil {
		return ""
	}
	prefix := fmt.Sprintf("placement.%s[%d]", list, i)
	var msgs []string
	for _, e := range f.Errors.Errors {
		if e.Field == prefix || strings.HasPrefix(e.Field, prefix+".") {
			msgs = append(msgs, e.Message)
		}
	}
	return strings.Join(msgs, "; ")
}

// HasPlacement opens the section on a template that sets any of it.
func (f Form) HasPlacement() bool {
	return len(f.Selectors)+len(f.Tolerations)+len(f.Affinities) > 0
}
