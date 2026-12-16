package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	planbv1 "github.com/sina-devel/planb/api/v1alpha1"
)

func TestCollector(t *testing.T) {
	s := runtime.NewScheme()
	utilruntime.Must(planbv1.AddToScheme(s))
	at := func(sec int64) *metav1.Time { t := metav1.NewTime(time.Unix(sec, 0)); return &t }
	nightly := map[string]string{planbv1.LabelSchedule: "nightly"}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(
		&planbv1.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "n1", Labels: nightly},
			Status: planbv1.BackupStatus{Phase: planbv1.BackupPhaseCompleted, StartTimestamp: at(1000), CompletionTimestamp: at(1060), SizeBytes: 100, Items: 2}},
		&planbv1.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "n2", Labels: nightly},
			Status: planbv1.BackupStatus{Phase: planbv1.BackupPhaseCompleted, StartTimestamp: at(2000), CompletionTimestamp: at(2030), SizeBytes: 200, Items: 3}},
		&planbv1.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "n3", Labels: nightly},
			Status: planbv1.BackupStatus{Phase: planbv1.BackupPhaseFailed, StartTimestamp: at(3000), CompletionTimestamp: at(3010)}},
		&planbv1.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "manual"}},
		&planbv1.Restore{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "r1"},
			Status: planbv1.RestoreStatus{Phase: planbv1.RestorePhaseFailedValidation, CompletionTimestamp: at(4000)}},
		&planbv1.Schedule{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "nightly"},
			Spec: planbv1.ScheduleSpec{Paused: true}, Status: planbv1.ScheduleStatus{LastScheduleTime: at(3000)}},
		&planbv1.BackupStorageLocation{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "default"},
			Status: planbv1.BackupStorageLocationStatus{Phase: planbv1.StorageLocationAvailable}},
		&planbv1.Notifier{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "tg"},
			Status: planbv1.NotifierStatus{Phase: planbv1.NotifierPhaseFailed}},
	).Build()

	want := `
# HELP planb_backup_last_duration_seconds Duration of the latest completed Backup, per schedule.
# TYPE planb_backup_last_duration_seconds gauge
planb_backup_last_duration_seconds{namespace="db",schedule="nightly"} 30
# HELP planb_backup_last_failure_timestamp_seconds Completion time of the latest failed Backup, per schedule (empty for manual backups).
# TYPE planb_backup_last_failure_timestamp_seconds gauge
planb_backup_last_failure_timestamp_seconds{namespace="db",schedule="nightly"} 3010
# HELP planb_backup_last_items Items (databases or objects) in the latest completed Backup, per schedule.
# TYPE planb_backup_last_items gauge
planb_backup_last_items{namespace="db",schedule="nightly"} 3
# HELP planb_backup_last_size_bytes Size of the latest completed Backup, per schedule.
# TYPE planb_backup_last_size_bytes gauge
planb_backup_last_size_bytes{namespace="db",schedule="nightly"} 200
# HELP planb_backup_last_success_timestamp_seconds Completion time of the latest completed Backup, per schedule (empty for manual backups).
# TYPE planb_backup_last_success_timestamp_seconds gauge
planb_backup_last_success_timestamp_seconds{namespace="db",schedule="nightly"} 2030
# HELP planb_backups Number of Backups by phase.
# TYPE planb_backups gauge
planb_backups{namespace="db",phase="Completed"} 2
planb_backups{namespace="db",phase="Failed"} 1
planb_backups{namespace="db",phase="New"} 1
# HELP planb_metrics_scrape_error 1 if planb resources could not be listed for this scrape.
# TYPE planb_metrics_scrape_error gauge
planb_metrics_scrape_error 0
# HELP planb_notifier_ready 1 if the Notifier is configured correctly and its last message was delivered.
# TYPE planb_notifier_ready gauge
planb_notifier_ready{name="tg",namespace="db"} 0
# HELP planb_restore_last_failure_timestamp_seconds Completion time of the latest failed Restore.
# TYPE planb_restore_last_failure_timestamp_seconds gauge
planb_restore_last_failure_timestamp_seconds{namespace="db"} 4000
# HELP planb_restores Number of Restores by phase.
# TYPE planb_restores gauge
planb_restores{namespace="db",phase="FailedValidation"} 1
# HELP planb_schedule_last_schedule_timestamp_seconds Time the Schedule last created a Backup.
# TYPE planb_schedule_last_schedule_timestamp_seconds gauge
planb_schedule_last_schedule_timestamp_seconds{name="nightly",namespace="db"} 3000
# HELP planb_schedule_paused 1 if the Schedule is paused.
# TYPE planb_schedule_paused gauge
planb_schedule_paused{name="nightly",namespace="db"} 1
# HELP planb_storage_location_available 1 if the BackupStorageLocation passed its last validation.
# TYPE planb_storage_location_available gauge
planb_storage_location_available{name="default",namespace="db"} 1
`
	if err := testutil.CollectAndCompare(&Collector{Reader: c}, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
}
