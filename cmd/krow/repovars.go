package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"krow/internal/krow/repovars"
	"krow/internal/kube"
)

// The repository sync Job's main container, as a mode of this binary — the -retain arrangement again.
//
// The Job (emit.RepoSyncJob) clones the repository into an emptyDir with the clone container every
// git job has, and this runs over the checkout: read host_vars and group_vars, write them into the
// repository's ConfigMap, exit. It needs the pod's ServiceAccount token and nothing of krow's — no
// data directory, no catalog, no database. krow's server process never runs this and never clones.

type repoVarsArgs struct {
	dir, namespace, project, url, revision string
	inventories                            []string
}

func repoVarsOnce(ctx context.Context, a repoVarsArgs, logger *slog.Logger) error {
	if a.dir == "" || a.namespace == "" || a.project == "" {
		return fmt.Errorf("-repo-vars needs -repo-vars-dir, -repo-vars-namespace and -repo-vars-project")
	}
	snap, err := repovars.Collect(a.dir)
	if err != nil {
		return err
	}
	snap.Inventories = repovars.ReadInventories(a.dir, a.inventories)
	for p, f := range snap.Inventories {
		if f.Error != "" {
			// Logged and kept: the inventory's page names it, and the variables are still worth writing.
			logger.Warn("inventory file not usable", "project", a.project, "path", p, "err", f.Error)
		}
	}
	head, _ := os.ReadFile(filepath.Join(a.dir, ".git", "HEAD"))
	m := repovars.Meta{Project: a.project, URL: a.url, Revision: a.revision, Commit: repovars.Commit(head)}
	clients, err := kube.New(ctx)
	if err != nil {
		return err
	}
	if err := repovars.Publish(ctx, clients.Typed, a.namespace, m, snap, time.Now()); err != nil {
		return err
	}
	files := 0
	for _, d := range snap.Dirs {
		for _, f := range d.Hosts {
			files += len(f)
		}
		for _, f := range d.Groups {
			files += len(f)
		}
	}
	logger.Info("repository variables written", "project", a.project, "revision", a.revision,
		"commit", m.Commit, "directories", len(snap.Dirs), "files", files, "inventories", len(snap.Inventories),
		"configMap", repovars.ConfigMapName(a.project))
	return nil
}
