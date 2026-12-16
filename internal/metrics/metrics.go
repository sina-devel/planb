// Package metrics exports the state of planb resources as Prometheus metrics.
//
// All values are computed from the cluster state at scrape time, so they are the same on every manager replica
// and survive restarts.
package metrics

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"

	planbv1 "github.com/sina-devel/planb/api/v1alpha1"
)

var (
	backups = prometheus.NewDesc("planb_backups",
		"Number of Backups by phase.", []string{"namespace", "phase"}, nil)
	restores = prometheus.NewDesc("planb_restores",
		"Number of Restores by phase.", []string{"namespace", "phase"}, nil)
	lastSuccess = prometheus.NewDesc("planb_backup_last_success_timestamp_seconds",
		"Completion time of the latest completed Backup, per schedule (empty for manual backups).", []string{"namespace", "schedule"}, nil)
	lastFailure = prometheus.NewDesc("planb_backup_last_failure_timestamp_seconds",
		"Completion time of the latest failed Backup, per schedule (empty for manual backups).", []string{"namespace", "schedule"}, nil)
	lastSize = prometheus.NewDesc("planb_backup_last_size_bytes",
		"Size of the latest completed Backup, per schedule.", []string{"namespace", "schedule"}, nil)
	lastItems = prometheus.NewDesc("planb_backup_last_items",
		"Items (databases or objects) in the latest completed Backup, per schedule.", []string{"namespace", "schedule"}, nil)
	lastDuration = prometheus.NewDesc("planb_backup_last_duration_seconds",
		"Duration of the latest completed Backup, per schedule.", []string{"namespace", "schedule"}, nil)
	restoreLastSuccess = prometheus.NewDesc("planb_restore_last_success_timestamp_seconds",
		"Completion time of the latest completed Restore.", []string{"namespace"}, nil)
	restoreLastFailure = prometheus.NewDesc("planb_restore_last_failure_timestamp_seconds",
		"Completion time of the latest failed Restore.", []string{"namespace"}, nil)
	schedulePaused = prometheus.NewDesc("planb_schedule_paused",
		"1 if the Schedule is paused.", []string{"namespace", "name"}, nil)
	scheduleLastRun = prometheus.NewDesc("planb_schedule_last_schedule_timestamp_seconds",
		"Time the Schedule last created a Backup.", []string{"namespace", "name"}, nil)
	locationAvailable = prometheus.NewDesc("planb_storage_location_available",
		"1 if the BackupStorageLocation passed its last validation.", []string{"namespace", "name"}, nil)
	notifierReady = prometheus.NewDesc("planb_notifier_ready",
		"1 if the Notifier is configured correctly and its last message was delivered.", []string{"namespace", "name"}, nil)
	scrapeError = prometheus.NewDesc("planb_metrics_scrape_error",
		"1 if planb resources could not be listed for this scrape.", nil, nil)
)

// Collector lists planb resources on every scrape.
type Collector struct {
	// Reader is usually the manager's cached client.
	Reader client.Reader
	// Timeout bounds the list calls of one scrape (default 10s).
	Timeout time.Duration
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{backups, restores, lastSuccess, lastFailure, lastSize, lastItems, lastDuration,
		restoreLastSuccess, restoreLastFailure, schedulePaused, scheduleLastRun, locationAvailable, notifierReady, scrapeError} {
		ch <- d
	}
}

type nsKey struct{ namespace, name string }

// latest keeps the newest timestamp per key and the object it came from.
type latest[T any] map[nsKey]struct {
	t   time.Time
	obj T
}

func (l latest[T]) add(k nsKey, t time.Time, obj T) {
	if cur, ok := l[k]; !ok || t.After(cur.t) {
		l[k] = struct {
			t   time.Time
			obj T
		}{t, obj}
	}
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var (
		bl planbv1.BackupList
		rl planbv1.RestoreList
		sl planbv1.ScheduleList
		ll planbv1.BackupStorageLocationList
		nl planbv1.NotifierList
	)
	for _, l := range []client.ObjectList{&bl, &rl, &sl, &ll, &nl} {
		if err := c.Reader.List(ctx, l); err != nil {
			slog.Warn("metrics: listing planb resources", "error", err)
			ch <- prometheus.MustNewConstMetric(scrapeError, prometheus.GaugeValue, 1)
			return
		}
	}
	ch <- prometheus.MustNewConstMetric(scrapeError, prometheus.GaugeValue, 0)

	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	unix := func(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

	phases := map[nsKey]int{}
	succeeded, failed := latest[*planbv1.Backup]{}, latest[*planbv1.Backup]{}
	for i := range bl.Items {
		b := &bl.Items[i]
		phase := string(b.Status.Phase)
		if phase == "" {
			phase = string(planbv1.BackupPhaseNew)
		}
		phases[nsKey{b.Namespace, phase}]++
		if b.Status.CompletionTimestamp == nil {
			continue
		}
		k := nsKey{b.Namespace, b.Labels[planbv1.LabelSchedule]}
		switch b.Status.Phase {
		case planbv1.BackupPhaseCompleted:
			succeeded.add(k, b.Status.CompletionTimestamp.Time, b)
		case planbv1.BackupPhaseFailed:
			failed.add(k, b.Status.CompletionTimestamp.Time, b)
		}
	}
	for k, n := range phases {
		gauge(backups, float64(n), k.namespace, k.name)
	}
	for k, v := range succeeded {
		gauge(lastSuccess, unix(v.t), k.namespace, k.name)
		gauge(lastSize, float64(v.obj.Status.SizeBytes), k.namespace, k.name)
		gauge(lastItems, float64(v.obj.Status.Items), k.namespace, k.name)
		if st := v.obj.Status.StartTimestamp; st != nil {
			gauge(lastDuration, v.t.Sub(st.Time).Seconds(), k.namespace, k.name)
		}
	}
	for k, v := range failed {
		gauge(lastFailure, unix(v.t), k.namespace, k.name)
	}

	phases = map[nsKey]int{}
	rsucceeded, rfailed := latest[struct{}]{}, latest[struct{}]{}
	for _, r := range rl.Items {
		phase := string(r.Status.Phase)
		if phase == "" {
			phase = string(planbv1.RestorePhaseNew)
		}
		phases[nsKey{r.Namespace, phase}]++
		if r.Status.CompletionTimestamp == nil {
			continue
		}
		k := nsKey{namespace: r.Namespace}
		switch r.Status.Phase {
		case planbv1.RestorePhaseCompleted:
			rsucceeded.add(k, r.Status.CompletionTimestamp.Time, struct{}{})
		case planbv1.RestorePhaseFailed, planbv1.RestorePhaseFailedValidation:
			rfailed.add(k, r.Status.CompletionTimestamp.Time, struct{}{})
		}
	}
	for k, n := range phases {
		gauge(restores, float64(n), k.namespace, k.name)
	}
	for k, v := range rsucceeded {
		gauge(restoreLastSuccess, unix(v.t), k.namespace)
	}
	for k, v := range rfailed {
		gauge(restoreLastFailure, unix(v.t), k.namespace)
	}

	for _, s := range sl.Items {
		gauge(schedulePaused, boolValue(s.Spec.Paused), s.Namespace, s.Name)
		if t := s.Status.LastScheduleTime; t != nil {
			gauge(scheduleLastRun, unix(t.Time), s.Namespace, s.Name)
		}
	}
	for _, l := range ll.Items {
		gauge(locationAvailable, boolValue(l.Status.Phase == planbv1.StorageLocationAvailable), l.Namespace, l.Name)
	}
	for _, n := range nl.Items {
		gauge(notifierReady, boolValue(n.Status.Phase == planbv1.NotifierPhaseReady), n.Namespace, n.Name)
	}
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
