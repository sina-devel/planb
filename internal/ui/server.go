// Package ui serves the optional planb web UI and its JSON API.
package ui

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	planbv1 "github.com/sina-devel/planb/api/v1alpha1"
	"github.com/sina-devel/planb/internal/auth"
	"github.com/sina-devel/planb/internal/controller"
)

//go:embed static
var static embed.FS

// Server is the UI HTTP server.
type Server struct {
	Client    client.Client
	Clientset kubernetes.Interface
	// Namespace restricts the UI to one namespace ("" = all namespaces).
	Namespace string
	ReadOnly  bool
	// Auth signs users in. Policy turns their identity into permissions (nil: only roles the provider grants).
	Auth   auth.Provider
	Policy *auth.Policy
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServerFS(sub))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /api/config", s.config)
	mux.HandleFunc("GET /api/overview", s.overview)
	mux.HandleFunc("GET /api/logs/{ns}/{job}", s.requires("logs:view", s.logs))
	// Create requests carry their namespace in the body and are authorized after decoding (decodeCreate).
	mux.HandleFunc("POST /api/backups", s.createBackup)
	mux.HandleFunc("DELETE /api/backups/{ns}/{name}", s.requires("backups:delete", s.deleteBackup))
	mux.HandleFunc("POST /api/restores", s.createRestore)
	mux.HandleFunc("DELETE /api/restores/{ns}/{name}", s.requires("restores:delete", s.deleteRestore))
	mux.HandleFunc("POST /api/schedules", s.createSchedule)
	mux.HandleFunc("DELETE /api/schedules/{ns}/{name}", s.requires("schedules:delete", s.deleteSchedule))
	mux.HandleFunc("POST /api/schedules/{ns}/{name}/{action}", s.requires("schedules:pause", s.toggleSchedule))
	mux.HandleFunc("POST /api/storagelocations", s.createStorageLocation)
	mux.HandleFunc("DELETE /api/storagelocations/{ns}/{name}", s.requires("storagelocations:delete", s.deleteStorageLocation))
	mux.HandleFunc("POST /api/notifiers", s.createNotifier)
	mux.HandleFunc("DELETE /api/notifiers/{ns}/{name}", s.requires("notifiers:delete", s.deleteNotifier))
	mux.HandleFunc("POST /api/notifiers/{ns}/{name}/test", s.requires("notifiers:test", s.testNotifier))
	if r, ok := s.Auth.(auth.Router); ok {
		r.Routes(mux)
	}
	return s.auth(mux)
}

type userKey struct{}

// user is the authenticated caller of a request.
type user struct {
	auth.Identity
	Access auth.Access
}

func userFrom(r *http.Request) *user {
	if u, ok := r.Context().Value(userKey{}).(*user); ok {
		return u
	}
	return &user{}
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/auth/") {
			next.ServeHTTP(w, r)
			return
		}
		// Session cookies are SameSite=Lax; also refuse cross-site writes from browsers that say so.
		if r.Method != http.MethodGet && r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeErr(w, http.StatusForbidden, fmt.Errorf("cross-site request refused"))
			return
		}
		id := s.Auth.Authenticate(r)
		if id == nil {
			s.Auth.Challenge(w, r)
			return
		}
		u := &user{Identity: *id, Access: s.Policy.Access(id)}
		if s.ReadOnly {
			u.Access = u.Access.ViewOnly()
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}

// authorize checks that the caller has permission need ("resource:verb") in namespace ns.
func (s *Server) authorize(r *http.Request, ns, need string) error {
	u := userFrom(r)
	if u.Access.Allowed(ns, need) {
		return nil
	}
	if s.ReadOnly && !strings.HasSuffix(need, ":view") {
		return fmt.Errorf("the UI is in read-only mode")
	}
	where := "in all namespaces"
	if ns != "" {
		where = "in namespace " + ns
	}
	who := u.Name
	if who == "" {
		who = "you"
	}
	return fmt.Errorf("%s may not %s %s (permission %s is required %s)", who, verbOf(need), resourceOf(need), need, where)
}

func resourceOf(perm string) string { res, _, _ := strings.Cut(perm, ":"); return res }
func verbOf(perm string) string     { _, verb, _ := strings.Cut(perm, ":"); return verb }

// requires wraps a handler for a {ns} route with a permission check.
func (s *Server) requires(need string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ns, err := s.namespace(r.PathValue("ns"))
		if err == nil {
			err = s.authorize(r, ns, need)
		}
		if err != nil {
			writeErr(w, http.StatusForbidden, err)
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// namespace resolves the namespace of a request, enforcing the configured restriction.
func (s *Server) namespace(ns string) (string, error) {
	if s.Namespace != "" {
		if ns != "" && ns != s.Namespace {
			return "", fmt.Errorf("namespace %q is not allowed", ns)
		}
		return s.Namespace, nil
	}
	return ns, nil
}

func (s *Server) config(w http.ResponseWriter, r *http.Request) {
	logout := ""
	if lp, ok := s.Auth.(auth.LogoutProvider); ok {
		logout = lp.LogoutURL()
	}
	u := userFrom(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"readOnly": s.ReadOnly, "namespace": s.Namespace, "auth": s.Auth.Name(), "logoutURL": logout,
		"user": u.Identity, "access": u.Access,
	})
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ns, err := s.namespace(r.URL.Query().Get("namespace"))
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	ctx := r.Context()
	opts := []client.ListOption{}
	if ns != "" {
		opts = append(opts, client.InNamespace(ns))
	}
	var (
		bsls      planbv1.BackupStorageLocationList
		backups   planbv1.BackupList
		schedules planbv1.ScheduleList
		restores  planbv1.RestoreList
		notifiers planbv1.NotifierList
	)
	for _, l := range []client.ObjectList{&bsls, &backups, &schedules, &restores, &notifiers} {
		if err := s.Client.List(ctx, l, opts...); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	// Only what the caller may view.
	access := userFrom(r).Access
	bsls.Items = filterVisible(bsls.Items, access, "storagelocations")
	backups.Items = filterVisible(backups.Items, access, "backups")
	schedules.Items = filterVisible(schedules.Items, access, "schedules")
	restores.Items = filterVisible(restores.Items, access, "restores")
	notifiers.Items = filterVisible(notifiers.Items, access, "notifiers")
	sort.Slice(backups.Items, func(i, j int) bool {
		return backups.Items[i].CreationTimestamp.After(backups.Items[j].CreationTimestamp.Time)
	})
	sort.Slice(restores.Items, func(i, j int) bool {
		return restores.Items[i].CreationTimestamp.After(restores.Items[j].CreationTimestamp.Time)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"storageLocations": bsls.Items,
		"backups":          backups.Items,
		"schedules":        schedules.Items,
		"restores":         restores.Items,
		"notifiers":        notifiers.Items,
	})
}

func filterVisible[T any, P interface {
	*T
	client.Object
}](items []T, access auth.Access, resource string) []T {
	out := items[:0]
	for i := range items {
		if access.Allowed(P(&items[i]).GetNamespace(), resource+":view") {
			out = append(out, items[i])
		}
	}
	return out
}

// secretRequest is a credentials Secret created together with the object that references it.
type secretRequest struct {
	Name string            `json:"name"`
	Data map[string]string `json:"data"`
}

// createMeta is common to all create requests.
type createMeta struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name,omitempty"`
	// Secrets are created before the object. Existing Secrets are never overwritten.
	Secrets []secretRequest `json:"secrets,omitempty"`
}

func (m *createMeta) meta() *createMeta { return m }

// createRequest is a create request and the permission it needs.
type createRequest interface {
	meta() *createMeta
	permission() string
}

func (r *createBackupRequest) permission() string {
	if r.Schedule != "" {
		return "schedules:run"
	}
	return "backups:create"
}
func (*createRestoreRequest) permission() string         { return "restores:create" }
func (*createScheduleRequest) permission() string        { return "schedules:create" }
func (*createStorageLocationRequest) permission() string { return "storagelocations:create" }
func (*createNotifierRequest) permission() string        { return "notifiers:create" }

// decodeCreate decodes a create request, resolves its namespace, checks the caller's permissions there and
// creates the requested Secrets.
func (s *Server) decodeCreate(w http.ResponseWriter, r *http.Request, req createRequest) (string, bool) {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return "", false
	}
	m := req.meta()
	ns, err := s.namespace(m.Namespace)
	if err != nil || ns == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("a valid namespace is required"))
		return "", false
	}
	err = s.authorize(r, ns, req.permission())
	if err == nil && len(m.Secrets) > 0 {
		err = s.authorize(r, ns, "secrets:create")
	}
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return "", false
	}
	for _, sr := range m.Secrets {
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sr.Name,
				Labels: map[string]string{planbv1.LabelManagedBy: "planb-ui"}},
			StringData: sr.Data,
		}
		if err := s.Client.Create(r.Context(), sec); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("creating secret %s: %w", sr.Name, err))
			return "", false
		}
	}
	return ns, true
}

type createBackupRequest struct {
	createMeta
	// Schedule creates the backup from a schedule's template ("run now").
	Schedule string              `json:"schedule,omitempty"`
	Spec     *planbv1.BackupSpec `json:"spec,omitempty"`
}

func (s *Server) createBackup(w http.ResponseWriter, r *http.Request) {
	req := &createBackupRequest{}
	ns, ok := s.decodeCreate(w, r, req)
	if !ok {
		return
	}
	var b *planbv1.Backup
	switch {
	case req.Schedule != "":
		sched := &planbv1.Schedule{}
		if err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: req.Schedule}, sched); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		b = controller.NewBackupFromSchedule(sched, time.Now())
	case req.Spec != nil:
		b = &planbv1.Backup{Spec: *req.Spec}
		b.Namespace = ns
	default:
		writeErr(w, http.StatusBadRequest, fmt.Errorf("either schedule or spec is required"))
		return
	}
	if req.Name != "" {
		b.Name = req.Name
	}
	if b.Name == "" {
		b.GenerateName = "manual-"
	}
	if err := s.Client.Create(r.Context(), b); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (s *Server) deleteBackup(w http.ResponseWriter, r *http.Request) {
	s.deleteObject(w, r, &planbv1.Backup{})
}

func (s *Server) deleteRestore(w http.ResponseWriter, r *http.Request) {
	s.deleteObject(w, r, &planbv1.Restore{})
}

func (s *Server) deleteObject(w http.ResponseWriter, r *http.Request, obj client.Object) {
	ns, err := s.namespace(r.PathValue("ns"))
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	obj.SetNamespace(ns)
	obj.SetName(r.PathValue("name"))
	if err := s.Client.Delete(r.Context(), obj); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type createRestoreRequest struct {
	createMeta
	Spec planbv1.RestoreSpec `json:"spec"`
}

func (s *Server) createRestore(w http.ResponseWriter, r *http.Request) {
	req := &createRestoreRequest{}
	ns, ok := s.decodeCreate(w, r, req)
	if !ok {
		return
	}
	rs := &planbv1.Restore{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: req.Name}, Spec: req.Spec}
	if rs.Name == "" {
		rs.GenerateName = req.Spec.BackupName + "-"
	}
	if err := s.Client.Create(r.Context(), rs); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, rs)
}

type createScheduleRequest struct {
	createMeta
	Spec planbv1.ScheduleSpec `json:"spec"`
}

func (s *Server) createSchedule(w http.ResponseWriter, r *http.Request) {
	req := &createScheduleRequest{}
	ns, ok := s.decodeCreate(w, r, req)
	if !ok {
		return
	}
	if _, err := controller.ParseSchedule(req.Spec.Schedule); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid schedule: %w", err))
		return
	}
	sched := &planbv1.Schedule{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: req.Name}, Spec: req.Spec}
	if err := s.Client.Create(r.Context(), sched); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, sched)
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	s.deleteObject(w, r, &planbv1.Schedule{})
}

type createStorageLocationRequest struct {
	createMeta
	Spec planbv1.BackupStorageLocationSpec `json:"spec"`
}

func (s *Server) createStorageLocation(w http.ResponseWriter, r *http.Request) {
	req := &createStorageLocationRequest{}
	ns, ok := s.decodeCreate(w, r, req)
	if !ok {
		return
	}
	bsl := &planbv1.BackupStorageLocation{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: req.Name}, Spec: req.Spec}
	if err := s.Client.Create(r.Context(), bsl); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, bsl)
}

func (s *Server) deleteStorageLocation(w http.ResponseWriter, r *http.Request) {
	s.deleteObject(w, r, &planbv1.BackupStorageLocation{})
}

type createNotifierRequest struct {
	createMeta
	Spec planbv1.NotifierSpec `json:"spec"`
}

func (s *Server) createNotifier(w http.ResponseWriter, r *http.Request) {
	req := &createNotifierRequest{}
	ns, ok := s.decodeCreate(w, r, req)
	if !ok {
		return
	}
	n := &planbv1.Notifier{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: req.Name}, Spec: req.Spec}
	if err := s.Client.Create(r.Context(), n); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, n)
}

func (s *Server) deleteNotifier(w http.ResponseWriter, r *http.Request) {
	s.deleteObject(w, r, &planbv1.Notifier{})
}

// testNotifier asks the operator to send a test message by changing the planb.sina-devel.github.io/test annotation.
func (s *Server) testNotifier(w http.ResponseWriter, r *http.Request) {
	ns, err := s.namespace(r.PathValue("ns"))
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	n := &planbv1.Notifier{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: r.PathValue("name")}}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, planbv1.AnnotationTest, time.Now().UTC().Format(time.RFC3339Nano))
	if err := s.Client.Patch(r.Context(), n, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) toggleSchedule(w http.ResponseWriter, r *http.Request) {
	ns, err := s.namespace(r.PathValue("ns"))
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	var paused bool
	switch r.PathValue("action") {
	case "pause":
		paused = true
	case "resume":
	default:
		writeErr(w, http.StatusNotFound, fmt.Errorf("unknown action"))
		return
	}
	sched := &planbv1.Schedule{}
	if err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: r.PathValue("name")}, sched); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	patch := client.MergeFrom(sched.DeepCopy())
	sched.Spec.Paused = paused
	if err := s.Client.Patch(r.Context(), sched, patch); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, sched)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	ns, err := s.namespace(r.PathValue("ns"))
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	text, err := s.jobLogs(r.Context(), ns, r.PathValue("job"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, text)
}

func (s *Server) jobLogs(ctx context.Context, ns, name string) (string, error) {
	job := &batchv1.Job{}
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, job); err != nil {
		return "", err
	}
	if job.Labels[planbv1.LabelManagedBy] != "planb" {
		return "", fmt.Errorf("job %s is not managed by planb", name)
	}
	sel, err := metav1.LabelSelectorAsSelector(job.Spec.Selector)
	if err != nil {
		return "", err
	}
	pods := &corev1.PodList{}
	if err := s.Client.List(ctx, pods, client.InNamespace(ns), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return "", err
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no pods found for job %s (it may have been cleaned up)", name)
	}
	sort.Slice(pods.Items, func(i, j int) bool {
		return pods.Items[i].CreationTimestamp.After(pods.Items[j].CreationTimestamp.Time)
	})
	raw, err := s.Clientset.CoreV1().Pods(ns).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{
		Container: "agent", TailLines: ptr.To[int64](2000),
	}).DoRaw(ctx)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ListenAndServe runs the server until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	slog.Info("ui listening", "addr", addr, "readOnly", s.ReadOnly, "namespace", s.Namespace, "auth", s.Auth.Name())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
