// Command planb is a Kubernetes backup & restore operator for PostgreSQL and S3 buckets.
//
//	planb manager   run the operator
//	planb agent     run a backup/restore task (used inside Jobs)
//	planb ui        serve the optional web UI
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	planbv1 "github.com/sina-devel/planb/api/v1alpha1"
	"github.com/sina-devel/planb/internal/agent"
	"github.com/sina-devel/planb/internal/auth"
	"github.com/sina-devel/planb/internal/controller"
	"github.com/sina-devel/planb/internal/metrics"
	"github.com/sina-devel/planb/internal/ui"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "manager":
		err = runManager(os.Args[2:])
	case "agent":
		err = runAgent()
	case "ui":
		err = runUI(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		slog.Error("exiting", "error", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: planb <manager|agent|ui|version> [flags]")
}

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(planbv1.AddToScheme(s))
	return s
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func runManager(args []string) error {
	fs := flag.NewFlagSet("manager", flag.ExitOnError)
	metricsAddr := fs.String("metrics-bind-address", ":8080", "metrics endpoint address (0 disables)")
	probeAddr := fs.String("health-probe-bind-address", ":8081", "health probe address")
	leaderElect := fs.Bool("leader-elect", false, "enable leader election")
	watchNamespace := fs.String("watch-namespace", os.Getenv("WATCH_NAMESPACE"), "only watch this namespace (default: all)")
	agentImage := fs.String("agent-image", os.Getenv("PLANB_AGENT_IMAGE"), "image used for backup/restore jobs")
	pullPolicy := fs.String("agent-image-pull-policy", envOr("PLANB_AGENT_IMAGE_PULL_POLICY", "IfNotPresent"), "pull policy for job images")
	defaultTTL := fs.Duration("default-backup-ttl", 720*time.Hour, "TTL for backups without spec.ttl (0 = keep forever)")
	jobTTL := fs.Int("job-ttl-seconds", 86400, "keep finished jobs for this many seconds")
	clusterName := fs.String("cluster-name", os.Getenv("PLANB_CLUSTER_NAME"), "cluster name shown in notifications")
	opts := zap.Options{}
	opts.BindFlags(fs)
	_ = fs.Parse(args)
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if *agentImage == "" {
		return fmt.Errorf("--agent-image (or PLANB_AGENT_IMAGE) is required")
	}

	scheme := newScheme()
	cacheOpts := cache.Options{
		// Only cache the Jobs we create.
		ByObject: map[client.Object]cache.ByObject{
			&batchv1.Job{}: {Label: labels.SelectorFromSet(labels.Set{planbv1.LabelManagedBy: "planb"})},
		},
	}
	if *watchNamespace != "" {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{*watchNamespace: {}}
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect,
		LeaderElectionID:       "planb.planb.sina-devel.github.io",
		Cache:                  cacheOpts,
	})
	if err != nil {
		return err
	}

	o := controller.Options{
		AgentImage:                 *agentImage,
		AgentImagePullPolicy:       corev1.PullPolicy(*pullPolicy),
		DefaultTTL:                 *defaultTTL,
		JobTTLSecondsAfterFinished: int32(*jobTTL),
	}
	if err := (&controller.BackupReconciler{
		Client: mgr.GetClient(), Scheme: scheme, APIReader: mgr.GetAPIReader(),
		Recorder: mgr.GetEventRecorder("planb-backup"), Options: o,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.RestoreReconciler{
		Client: mgr.GetClient(), Scheme: scheme, APIReader: mgr.GetAPIReader(),
		Recorder: mgr.GetEventRecorder("planb-restore"), Options: o,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.ScheduleReconciler{
		Client: mgr.GetClient(), Scheme: scheme, Recorder: mgr.GetEventRecorder("planb-schedule"),
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.StorageLocationReconciler{
		Client: mgr.GetClient(), Scheme: scheme, APIReader: mgr.GetAPIReader(),
		Recorder: mgr.GetEventRecorder("planb-storagelocation"),
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.NotifierReconciler{
		Client: mgr.GetClient(), Scheme: scheme, APIReader: mgr.GetAPIReader(),
		Recorder: mgr.GetEventRecorder("planb-notifier"), ClusterName: *clusterName,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	for _, restores := range []bool{false, true} {
		if err := (&controller.NotificationReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(),
			Recorder: mgr.GetEventRecorder("planb-notifier"), ClusterName: *clusterName, Restores: restores,
		}).SetupWithManager(mgr); err != nil {
			return err
		}
	}
	ctrlmetrics.Registry.MustRegister(&metrics.Collector{Reader: mgr.GetClient()})
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	ctrl.Log.Info("starting manager", "version", version, "agentImage", *agentImage, "watchNamespace", *watchNamespace)
	return mgr.Start(ctrl.SetupSignalHandler())
}

func runAgent() error {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return agent.Run(ctx)
}

func runUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	addr := fs.String("bind-address", envOr("PLANB_UI_ADDR", ":8090"), "listen address")
	ns := fs.String("namespace", os.Getenv("PLANB_UI_NAMESPACE"), "restrict the UI to one namespace")
	readOnly := fs.Bool("read-only", os.Getenv("PLANB_UI_READ_ONLY") == "true", "disable all mutating actions")
	basicAuthRole := fs.String("basic-auth-role", envOr("PLANB_UI_BASIC_AUTH_ROLE", "admin"), "role of the basic auth user: viewer, operator, admin or a role from --rbac-config")
	rbacConfig := fs.String("rbac-config", os.Getenv("PLANB_UI_RBAC_CONFIG"), "YAML file defining custom roles and mapping users and groups to roles")
	issuer := fs.String("oidc-issuer-url", os.Getenv("PLANB_UI_OIDC_ISSUER_URL"), "OpenID Connect issuer; enables OIDC sign-in")
	clientID := fs.String("oidc-client-id", os.Getenv("PLANB_UI_OIDC_CLIENT_ID"), "OIDC client ID")
	redirectURL := fs.String("oidc-redirect-url", os.Getenv("PLANB_UI_OIDC_REDIRECT_URL"), "external UI URL + /auth/callback")
	scopes := fs.String("oidc-scopes", envOr("PLANB_UI_OIDC_SCOPES", "profile,email"), "comma-separated scopes besides openid")
	usernameClaim := fs.String("oidc-username-claim", envOr("PLANB_UI_OIDC_USERNAME_CLAIM", "email"), "claim that names the user in role bindings")
	groupsClaim := fs.String("oidc-groups-claim", envOr("PLANB_UI_OIDC_GROUPS_CLAIM", "groups"), "claim that lists the user's groups")
	defaultTTL, err := time.ParseDuration(envOr("PLANB_UI_OIDC_SESSION_TTL", "12h"))
	if err != nil {
		return fmt.Errorf("PLANB_UI_OIDC_SESSION_TTL: %w", err)
	}
	sessionTTL := fs.Duration("oidc-session-ttl", defaultTTL, "how long an OIDC sign-in lasts")
	_ = fs.Parse(args)

	var policy *auth.Policy
	if *rbacConfig != "" {
		if policy, err = auth.LoadPolicy(*rbacConfig); err != nil {
			return err
		}
	}
	provider, err := uiAuthProvider(policy, *basicAuthRole, oidcFlags{
		issuer: *issuer, clientID: *clientID, redirectURL: *redirectURL, scopes: *scopes,
		usernameClaim: *usernameClaim, groupsClaim: *groupsClaim, sessionTTL: *sessionTTL,
	})
	if err != nil {
		return err
	}

	cfg := ctrl.GetConfigOrDie()
	c, err := client.New(cfg, client.Options{Scheme: newScheme()})
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	srv := &ui.Server{
		Client:    c,
		Clientset: cs,
		Namespace: *ns,
		ReadOnly:  *readOnly,
		Auth:      provider,
		Policy:    policy,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.ListenAndServe(ctx, *addr)
}

type oidcFlags struct {
	issuer, clientID, redirectURL, scopes, usernameClaim, groupsClaim string
	sessionTTL                                                        time.Duration
}

// uiAuthProvider picks the UI's sign-in method: OIDC when an issuer is set, else basic auth when a username is set,
// else none. Secrets are only read from the environment, to keep them out of process listings.
func uiAuthProvider(policy *auth.Policy, basicAuthRole string, o oidcFlags) (auth.Provider, error) {
	if _, ok := policy.Grant(basicAuthRole, nil); !ok {
		return nil, fmt.Errorf("--basic-auth-role: unknown role %q", basicAuthRole)
	}
	username, password := os.Getenv("PLANB_UI_USERNAME"), os.Getenv("PLANB_UI_PASSWORD")
	switch {
	case o.issuer != "":
		if username != "" {
			slog.Warn("OIDC is enabled, so basic auth is ignored")
		}
		if policy == nil {
			slog.Warn("OIDC is enabled without --rbac-config: signed-in users have no access")
		}
		sessions := auth.NewSessions([]byte(os.Getenv("PLANB_UI_SESSION_KEY")), o.sessionTTL, strings.HasPrefix(o.redirectURL, "https://"))
		sessions.KeepGroup = policy.UsesGroup
		return auth.NewOIDC(auth.OIDCConfig{
			IssuerURL: o.issuer, ClientID: o.clientID, ClientSecret: os.Getenv("PLANB_UI_OIDC_CLIENT_SECRET"),
			RedirectURL: o.redirectURL, Scopes: splitList(o.scopes),
			UsernameClaim: o.usernameClaim, GroupsClaim: o.groupsClaim,
		}, sessions)
	case username != "" || password != "":
		return &auth.Basic{Username: username, Password: password, Role: basicAuthRole}, nil
	}
	// No authentication: everyone who reaches the UI may do everything.
	return &auth.Anonymous{Role: "admin"}, nil
}
