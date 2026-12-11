package repovars

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/model"
)

// The ConfigMap one repository's variables live in, and what is on it.
const (
	keyVars     = "vars.json"
	keyTooLarge = "tooLarge"

	AnnotationRevision = "krow.dev/revision"
	AnnotationCommit   = "krow.dev/commit"
	AnnotationURL      = "krow.dev/url"
	AnnotationSyncedAt = "krow.dev/synced-at"

	LabelKind      = "krow.dev/kind"
	LabelKindValue = "repo-vars"
	LabelProject   = "krow.dev/project"
)

// MaxBytes is what the variables may take in the ConfigMap. The apiserver refuses an object over
// 1 MiB, and the metadata and annotations need some of that; past this, the ConfigMap records the size
// alone and the screens say so, rather than the Job failing and the screens showing the last sync as if
// it were current.
const MaxBytes = 900 * 1024

// ConfigMapName is the ConfigMap holding project's variables.
func ConfigMapName(project string) string { return "krow-repo-vars-" + project }

// Meta is where a snapshot came from.
type Meta struct {
	Project  string
	URL      string
	Revision string // what the repository follows: a branch, a tag or a commit
	Commit   string // what the clone checked out
}

// Publish writes snap into project's ConfigMap: created the first time, replaced after. Called by the
// sync Job, with its own ServiceAccount — krow never calls it.
func Publish(ctx context.Context, client kubernetes.Interface, namespace string, m Meta, snap Snapshot, now time.Time) error {
	body, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("encode the variables of %s: %w", m.Project, err)
	}
	data := map[string]string{keyVars: string(body)}
	if len(body) > MaxBytes {
		data = map[string]string{keyTooLarge: strconv.Itoa(len(body))}
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ConfigMapName(m.Project),
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "krow",
				LabelKind:                      LabelKindValue,
				LabelProject:                   m.Project,
			},
			Annotations: map[string]string{
				AnnotationRevision: m.Revision,
				AnnotationCommit:   m.Commit,
				AnnotationURL:      m.URL,
				AnnotationSyncedAt: now.UTC().Format(time.RFC3339),
				// Argo CD would otherwise show it as an extraneous object of the release.
				"argocd.argoproj.io/compare-options": "IgnoreExtraneous",
			},
		},
		Data: data,
	}
	cms := client.CoreV1().ConfigMaps(namespace)
	_, err = cms.Create(ctx, cm, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// A merge patch that names both keys, the absent one as null, so a snapshot that has become
		// too large drops the stale variables and one that fits again drops the size.
		patchData := map[string]any{keyVars: nil, keyTooLarge: nil}
		for k, v := range data {
			patchData[k] = v
		}
		patch, mErr := json.Marshal(map[string]any{
			"metadata": map[string]any{"labels": cm.Labels, "annotations": cm.Annotations},
			"data":     patchData,
		})
		if mErr != nil {
			return mErr
		}
		_, err = cms.Patch(ctx, cm.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	}
	if err != nil {
		return fmt.Errorf("write ConfigMap %s/%s: %w", namespace, cm.Name, err)
	}
	return nil
}

// State is what the screens know of one repository's variables.
type State struct {
	// Synced is false until a sync Job has written the ConfigMap.
	Synced   bool
	Meta     Meta
	SyncedAt time.Time
	// TooLarge is the encoded size when it was over MaxBytes; the snapshot is then empty.
	TooLarge int
	Snapshot Snapshot
}

// Stale reports a snapshot taken for another URL or revision than the repository now has: a sync is
// due, or running.
func (s State) Stale(url, revision string) bool {
	return s.Synced && (s.Meta.URL != url || s.Meta.Revision != revision)
}

// Reader reads the ConfigMaps the sync Jobs write. A get per page view: one small object, and caching
// it would be state this process has to keep true.
type Reader struct {
	Client    kubernetes.Interface
	Namespace string
}

// Read returns project's variables. A missing ConfigMap is not an error: it is State{Synced: false}.
func (r Reader) Read(ctx context.Context, namespace, project string) (State, error) {
	if r.Client == nil {
		return State{}, nil
	}
	if namespace == "" {
		namespace = r.Namespace
	}
	cm, err := r.Client.CoreV1().ConfigMaps(namespace).Get(ctx, ConfigMapName(project), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("read the variables of repository %s: %w", project, err)
	}
	return Decode(cm)
}

// Decode reads a repo-vars ConfigMap.
func Decode(cm *corev1.ConfigMap) (State, error) {
	a := cm.Annotations
	st := State{Synced: true, Meta: Meta{
		Project: cm.Labels[LabelProject], URL: a[AnnotationURL],
		Revision: a[AnnotationRevision], Commit: a[AnnotationCommit],
	}}
	st.SyncedAt, _ = time.Parse(time.RFC3339, a[AnnotationSyncedAt])
	if n, ok := cm.Data[keyTooLarge]; ok {
		st.TooLarge, _ = strconv.Atoi(n)
		return st, nil
	}
	if err := json.Unmarshal([]byte(cm.Data[keyVars]), &st.Snapshot); err != nil {
		return st, fmt.Errorf("decode ConfigMap %s: %w", cm.Name, err)
	}
	return st, nil
}

// Commit reads the commit a checkout is at from its .git/HEAD, without git: the sync container runs
// krow's image, which has no git in it. The clone leaves HEAD detached, so it holds the sha itself.
func Commit(head []byte) string {
	s := string(head)
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	if len(s) == 40 || len(s) == 64 {
		return s
	}
	return ""
}

// HasInventories reports whether the snapshot read every one of paths. A too-large snapshot read none.
func (s State) HasInventories(paths []string) bool {
	for _, p := range paths {
		if _, ok := s.Snapshot.Inventories[p]; !ok {
			return false
		}
	}
	return true
}

// Inventory is the file at path as the last sync read it, in the form model.InventorySpec carries it,
// and its INI view; ok is false when no sync has read it yet.
func (s State) Inventory(path string) (synced model.SyncedInventory, ini string, ok bool) {
	if s.TooLarge > 0 {
		return model.SyncedInventory{Commit: s.Meta.Commit, Error: fmt.Sprintf(
			"the repository's variables and inventories take %d KiB, over the %d KiB a sync may write",
			s.TooLarge/1024, MaxBytes/1024)}, "", true
	}
	f, ok := s.Snapshot.Inventories[path]
	if !ok {
		return model.SyncedInventory{}, "", false
	}
	return model.SyncedInventory{Commit: s.Meta.Commit, File: f.File, YAML: f.YAML, Error: f.Error}, f.INI, true
}

// Resolve fills a repository-sourced inventory from the state of its repository's sync: Synced, and
// Content with the INI view every parser reads. An inventory with no source is returned unchanged.
// Not synced yet leaves Synced nil and Content empty, which apply refuses by name.
func Resolve(spec model.InventorySpec, st State) model.InventorySpec {
	if spec.Source == nil {
		return spec
	}
	synced, ini, ok := st.Inventory(spec.Source.Path)
	if !ok {
		return spec
	}
	spec.Synced, spec.Content = &synced, ini
	return spec
}
