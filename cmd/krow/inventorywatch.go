package main

import (
	"context"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"krow/internal/krow/follow"
	"krow/internal/krow/repovars"
)

// watchSyncedInventories re-applies the templates of a repository-sourced inventory when a sync Job
// rewrites its file (follow.Inventories). It watches only the sync Jobs' ConfigMaps, by label, in the
// jobs namespace, with the list and watch on ConfigMaps the chart already grants there.
//
// The initial list is not acted on: those ConfigMaps were written before this process started, and the
// templates using them were applied from them then. A restart re-applies nothing.
func watchSyncedInventories(ctx context.Context, client kubernetes.Interface, namespace string,
	f follow.Inventories, logger *slog.Logger) error {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 30*time.Minute,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.LabelSelector = repovars.LabelKind + "=" + repovars.LabelKindValue
		}))
	inf := factory.Core().V1().ConfigMaps().Informer()
	changed := func(before, after *corev1.ConfigMap) {
		// Checked again here: the selector is the apiserver's filter, and demo mode's fake cluster
		// does not apply one.
		if after.Labels[repovars.LabelKind] != repovars.LabelKindValue {
			return
		}
		var old repovars.State
		if before != nil {
			if before.ResourceVersion == after.ResourceVersion {
				return // a resync, not a write
			}
			old, _ = repovars.Decode(before)
		}
		now, err := repovars.Decode(after)
		if err != nil {
			logger.Warn("read a repository sync", "configMap", after.Name, "err", err)
			return
		}
		if _, err := f.Changed(ctx, after.Namespace, now.Meta.Project, old, now); err != nil {
			logger.Error("re-apply the templates of a synced inventory", "project", now.Meta.Project, "err", err)
		}
	}
	if _, err := inf.AddEventHandler(cache.ResourceEventHandlerDetailedFuncs{
		AddFunc: func(obj any, initial bool) {
			if cm, ok := obj.(*corev1.ConfigMap); ok && !initial {
				changed(nil, cm)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			before, ok1 := oldObj.(*corev1.ConfigMap)
			after, ok2 := newObj.(*corev1.ConfigMap)
			if ok1 && ok2 {
				changed(before, after)
			}
		},
	}); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	<-ctx.Done()
	factory.Shutdown()
	return nil
}
