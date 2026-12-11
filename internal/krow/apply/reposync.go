package apply

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/repovars"
)

// CredentialLookup is the library read a sync needs: the repository's clone credential, by name.
type CredentialLookup interface {
	GetCredentialByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Credential, error)
}

// InventoryPaths is the library read that tells a sync which inventory files to read.
type InventoryPaths interface {
	InventoryPathsFromProject(ctx context.Context, namespace, project string) ([]string, error)
}

// RepoSyncer starts the repository sync Job (emit.RepoSyncJob) — the one cluster write for the
// variables screens. It creates a Job and reads the ConfigMap the Job writes; it never clones and never
// reads a Secret.
type RepoSyncer struct {
	Client  kubernetes.Interface
	Builder *emit.Builder
	// Image is krow's own image, which runs the collector. Empty switches syncing off: Sync then says
	// so, and the screens show the repository as never synced.
	Image          string
	ServiceAccount string
	Credentials    CredentialLookup
	// Inventories names the files inventories take from the repository. Nil reads none.
	Inventories InventoryPaths
	Now         func() time.Time
}

// ErrRepoSyncOff means no image was configured for the sync Job.
var ErrRepoSyncOff = errors.New("repository sync is not configured (--repo-sync-image)")

// Sync starts a sync of p and reports whether it did.
//
// Without force it starts one only when the variables on file are not this repository's as it now is
// — never synced, or synced at another URL or revision — so a repository saved unchanged, or a
// Project CR resynced by its informer, starts nothing. force is the screen's Sync button: a branch
// moves without krow hearing of it, and only a person knows it is worth looking again. Either way a
// sync already running for p is left to finish rather than doubled.
func (s RepoSyncer) Sync(ctx context.Context, p model.Project, force bool) (bool, error) {
	if s.Client == nil {
		return false, fmt.Errorf("sync repository %s: %w", p.Name, port.ErrClusterUnavailable)
	}
	if s.Image == "" {
		return false, ErrRepoSyncOff
	}
	if p.Spec.DefaultRevision == "" {
		return false, nil // nothing to check out; the repository screen already asks for a revision
	}
	var paths []string
	if s.Inventories != nil {
		var err error
		if paths, err = s.Inventories.InventoryPathsFromProject(ctx, p.Namespace, p.Name); err != nil {
			return false, fmt.Errorf("sync repository %s: %w", p.Name, err)
		}
	}
	if !force {
		st, err := repovars.Reader{Client: s.Client}.Read(ctx, p.Namespace, p.Name)
		if err != nil {
			return false, err
		}
		// Current, and holding every inventory file now asked for: an inventory newly pointed at this
		// repository is a reason to sync even at the same revision.
		if st.Synced && !st.Stale(p.Spec.URL, p.Spec.DefaultRevision) && st.HasInventories(paths) {
			return false, nil
		}
	}
	running, err := s.Running(ctx, p)
	if err != nil || running {
		return false, err
	}
	secret := ""
	if p.Spec.CredentialRef != "" {
		// In the repository's own organisation: the credential a repository clones with is one its
		// organisation can see, which is what the repository form checked when it was saved.
		scope := model.AllOrganisations()
		if p.Organisation != "" {
			scope = model.ScopeOf(p.Organisation)
		}
		cred, err := s.Credentials.GetCredentialByName(ctx, p.Namespace, p.Spec.CredentialRef, scope)
		if err != nil {
			return false, fmt.Errorf("sync repository %s: credential %q: %w", p.Name, p.Spec.CredentialRef, err)
		}
		secret = cred.Spec.SecretName
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	job, err := s.Builder.RepoSyncJob(emit.RepoSync{
		Project: p, CredentialsSecret: secret, Image: s.Image, ServiceAccount: s.ServiceAccount,
		InventoryPaths: paths, Now: now(),
	})
	if err != nil {
		return false, err
	}
	if _, err := s.Client.BatchV1().Jobs(p.Namespace).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		return false, fmt.Errorf("create sync Job %s/%s: %w", p.Namespace, job.Name, err)
	}
	return true, nil
}

// Running reports whether a sync Job for p has not finished yet.
func (s RepoSyncer) Running(ctx context.Context, p model.Project) (bool, error) {
	if s.Client == nil {
		return false, nil
	}
	jobs, err := s.Client.BatchV1().Jobs(p.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: emit.LabelKind + "=" + emit.KindRepoSync + "," + emit.LabelProject + "=" + p.Name,
	})
	if err != nil {
		return false, fmt.Errorf("list the sync Jobs of %s: %w", p.Name, err)
	}
	for _, j := range jobs.Items {
		if j.Status.Succeeded == 0 && j.Status.Failed == 0 {
			return true, nil
		}
	}
	return false, nil
}

// LastFailed reports whether the newest sync Job of p failed — the screen's "sync failed" badge, read
// from the Job Kubernetes kept (ttlSecondsAfterFinished) and gone with it.
func (s RepoSyncer) LastFailed(ctx context.Context, p model.Project) (bool, error) {
	if s.Client == nil {
		return false, nil
	}
	jobs, err := s.Client.BatchV1().Jobs(p.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: emit.LabelKind + "=" + emit.KindRepoSync + "," + emit.LabelProject + "=" + p.Name,
	})
	if err != nil {
		return false, err
	}
	var newest string
	failed := false
	for _, j := range jobs.Items {
		// Names end with the start second in base 36, fixed width for decades: they sort by time.
		if j.Name > newest {
			newest, failed = j.Name, j.Status.Failed > 0
		}
	}
	return failed, nil
}
