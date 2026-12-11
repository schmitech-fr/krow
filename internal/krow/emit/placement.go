package emit

import (
	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
)

// applyPlacement copies a template's placement onto the pod: nodeSelector, tolerations, and one
// required node-affinity term.
//
// On the one pod spec both the CronJob's jobTemplate and a launched Job are built from, so where a
// scheduled run lands and where a manual run lands cannot differ. Nothing is set when the template says
// nothing: an empty nodeSelector map or an empty Affinity is not the same object as an absent one to a
// diff, and every golden without placement must stay byte-identical.
//
// The values were validated by model.Validate; this is a copy, not a second check. Kubernetes enforces
// all of it — krow never looks at a node.
func applyPlacement(pod *corev1.PodSpec, p model.PlacementSpec) {
	if len(p.NodeSelector) > 0 {
		pod.NodeSelector = make(map[string]string, len(p.NodeSelector))
		for _, l := range p.NodeSelector {
			pod.NodeSelector[l.Key] = l.Value
		}
	}
	for _, t := range p.Tolerations {
		pod.Tolerations = append(pod.Tolerations, corev1.Toleration{
			Key:               t.Key,
			Operator:          corev1.TolerationOperator(t.Operator),
			Value:             t.Value,
			Effect:            corev1.TaintEffect(t.Effect),
			TolerationSeconds: t.TolerationSeconds,
		})
	}
	if len(p.NodeAffinity) > 0 {
		term := corev1.NodeSelectorTerm{}
		for _, r := range p.NodeAffinity {
			term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{
				Key:      r.Key,
				Operator: corev1.NodeSelectorOperator(r.Operator),
				Values:   append([]string(nil), r.Values...),
			})
		}
		pod.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{term},
			},
		}}
	}
}
