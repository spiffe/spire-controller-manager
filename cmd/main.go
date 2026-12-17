/*
Copyright 2021 SPIRE Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"text/template"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"

	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	k8sMetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	"github.com/spiffe/spire-controller-manager/internal/controller"
	"github.com/spiffe/spire-controller-manager/pkg/common/tlspolicy"
	"github.com/spiffe/spire-controller-manager/pkg/metrics"
	"github.com/spiffe/spire-controller-manager/pkg/reconciler"
	"github.com/spiffe/spire-controller-manager/pkg/spireapi"
	"github.com/spiffe/spire-controller-manager/pkg/spireentry"
	"github.com/spiffe/spire-controller-manager/pkg/spirefederationrelationship"
	"github.com/spiffe/spire-controller-manager/pkg/webhookmanager"
	//+kubebuilder:scaffold:imports
)

type Config struct {
	ctrlConfig            spirev1alpha1.ControllerManagerConfig
	options               ctrl.Options
	ignoreNamespacesRegex []*regexp.Regexp
	parentIDTemplate      *template.Template
	reconcile             spirev1alpha1.ReconcileConfig
}

const (
	defaultSPIREServerSocketPath = "/spire-server/api.sock"
	defaultGCInterval            = 10 * time.Second
	defaultLogLevel              = "info"
	defaultLogEncoding           = "console"
	k8sDefaultService            = "kubernetes.default.svc"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = zap.New(zap.UseDevMode(true)).WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(spirev1alpha1.AddToScheme(scheme))

	k8sMetrics.Registry.MustRegister(
		metrics.PromCounters[metrics.StaticEntryFailures],
	)
	//+kubebuilder:scaffold:scheme
}

func main() {
	mainConfig, err := parseConfig()
	if err != nil {
		setupLog.Error(err, "error parsing configuration")
		os.Exit(1)
	}

	if mainConfig.ctrlConfig.StaticManifestPath != nil {
		if err := staticRun(mainConfig); err != nil {
			os.Exit(1)
		}
		return
	}

	if err := run(mainConfig); err != nil {
		os.Exit(1)
	}
}

func addDotSuffix(val string) string {
	if val != "" && !strings.HasSuffix(val, ".") {
		val += "."
	}
	return val
}

// clusterSPIFFEIDCacheLabels derives the label set used to restrict the
// ClusterSPIFFEID informer cache from the given configuration. If
// FilterByClassName is set, it is merged into (and takes precedence over)
// ClusterSPIFFEIDLabelSelector.
func clusterSPIFFEIDCacheLabels(ctrlConfig spirev1alpha1.ControllerManagerConfig) map[string]string {
	cacheLabels := maps.Clone(ctrlConfig.ClusterSPIFFEIDLabelSelector)
	if ctrlConfig.FilterByClassName {
		if cacheLabels == nil {
			cacheLabels = make(map[string]string, 1)
		}
		cacheLabels[spirev1alpha1.ClassNameLabel] = ctrlConfig.ClassName
	}
	return cacheLabels
}

// resolveSPIREServerConn determines how the controller manager will connect
// to the SPIRE Server: either over the local Unix domain socket
// (SPIREServerSocketPath), or over TCP using SPIFFE mTLS
// (SPIREServerAddress). The two are mutually exclusive. If neither is set
// (and the deprecated spire-api-socket flag is unset), the default socket
// path is used.
func resolveSPIREServerConn(ctrlConfig *spirev1alpha1.ControllerManagerConfig, spireAPISocketFlag string) error {
	if ctrlConfig.WorkloadAPIAddr != "" && ctrlConfig.SPIREServerAddress == "" {
		return errors.New("workloadAPIAddr requires spireServerAddress to be set")
	}

	if ctrlConfig.SPIREServerAddress != "" {
		if spireAPISocketFlag != "" {
			return errors.New("spireServerAddress and the spire-api-socket flag are mutually exclusive")
		}
		if ctrlConfig.SPIREServerSocketPath != "" {
			return errors.New("spireServerSocketPath and spireServerAddress are mutually exclusive")
		}
		if ctrlConfig.EntryIDPrefix == "" {
			return errors.New("spireServerAddress requires a non-empty entryIDPrefix")
		}
		return nil
	}

	switch {
	case ctrlConfig.SPIREServerSocketPath == "" && spireAPISocketFlag == "":
		// Neither is set. Use the default.
		ctrlConfig.SPIREServerSocketPath = defaultSPIREServerSocketPath
	case ctrlConfig.SPIREServerSocketPath != "" && spireAPISocketFlag == "":
		// Configuration file value is set. Use it.
	case ctrlConfig.SPIREServerSocketPath == "" && spireAPISocketFlag != "":
		// Deprecated flag value is set. Use it but warn.
		ctrlConfig.SPIREServerSocketPath = spireAPISocketFlag
		setupLog.Error(nil, "The spire-api-socket flag is deprecated and will be removed in a future release; use the configuration file instead")
	case ctrlConfig.SPIREServerSocketPath != "" && spireAPISocketFlag != "":
		// Both are set. Warn and ignore the deprecated flag.
		setupLog.Error(nil, "Ignoring deprecated spire-api-socket flag which will be removed in a future release")
	}

	return nil
}

func parseConfig() (Config, error) {
	var retval Config
	var configFileFlag string
	var spireAPISocketFlag string
	var expandEnvFlag bool
	flag.StringVar(&configFileFlag, "config", "",
		"The controller will load its initial configuration from this file. "+
			"Omit this flag to use the default configuration values. "+
			"Command-line flags override configuration from this file.")
	flag.StringVar(&spireAPISocketFlag, "spire-api-socket", "", "The path to the SPIRE API socket (deprecated; use the config file)")
	flag.BoolVar(&expandEnvFlag, "expand-env", false, "Expand environment variables in SPIRE Controller Manager config file")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	// Set default values
	retval.ctrlConfig = spirev1alpha1.ControllerManagerConfig{
		IgnoreNamespaces:                   []string{"kube-system", "kube-public", "spire-system"},
		GCInterval:                         defaultGCInterval,
		ValidatingWebhookConfigurationName: "spire-controller-manager-webhook",
		LogLevel:                           defaultLogLevel,
		LogEncoding:                        defaultLogEncoding,
	}

	retval.options = ctrl.Options{Scheme: scheme}

	if configFileFlag != "" {
		if err := spirev1alpha1.LoadOptionsFromFile(configFileFlag, scheme, &retval.options, &retval.ctrlConfig, expandEnvFlag); err != nil {
			return retval, fmt.Errorf("unable to load the config file: %w", err)
		}
		if retval.ctrlConfig.GCInterval <= 0 {
			retval.ctrlConfig.GCInterval = defaultGCInterval
		}
		for _, ignoredNamespace := range retval.ctrlConfig.IgnoreNamespaces {
			regex, err := regexp.Compile(ignoredNamespace)
			if err != nil {
				return retval, fmt.Errorf("unable to compile ignore namespaces regex: %w", err)
			}

			retval.ignoreNamespacesRegex = append(retval.ignoreNamespacesRegex, regex)
		}
	}

	// Parse log flags
	if err := setLogger(&opts, retval.ctrlConfig.LogLevel, retval.ctrlConfig.LogEncoding); err != nil {
		return retval, fmt.Errorf("unable to parse log level: %w", err)
	}
	setupLog.Info("Logger configured", "level", opts.Level)

	// Determine how to connect to the SPIRE Server (local socket or TCP
	// address).
	if err := resolveSPIREServerConn(&retval.ctrlConfig, spireAPISocketFlag); err != nil {
		return retval, err
	}

	// Attempt to auto detect cluster domain if it wasn't specified
	if retval.ctrlConfig.ClusterDomain == "" {
		clusterDomain, err := autoDetectClusterDomain()
		if err != nil {
			setupLog.Error(err, "unable to autodetect cluster domain")
		}

		retval.ctrlConfig.ClusterDomain = clusterDomain
	}

	if retval.ctrlConfig.ParentIDTemplate != "" {
		var err error
		retval.parentIDTemplate, err = template.New("customParentIDTemplate").Parse(retval.ctrlConfig.ParentIDTemplate)
		if err != nil {
			return retval, fmt.Errorf("unable to parse parent ID template: %w", err)
		}
	}

	if retval.ctrlConfig.Reconcile == nil {
		retval.reconcile.ClusterFederatedTrustDomains = true
		retval.reconcile.ClusterStaticEntries = true
		if retval.ctrlConfig.StaticManifestPath == nil {
			// Static mode default is to have ClusterSPIFFEID syncing off (unsupported). Non static mode syncing on.
			retval.reconcile.ClusterSPIFFEIDs = true
		}
	} else {
		retval.reconcile = *retval.ctrlConfig.Reconcile
	}

	if retval.ctrlConfig.StaticManifestPath != nil {
		if retval.options.LeaderElection {
			return retval, errors.New("the Leader election is not possible with static manifests")
		}
		if retval.reconcile.ClusterSPIFFEIDs {
			return retval, errors.New("ClusterSPIFFEID reconciliation is not possible with static manifests")
		}
	}

	if err := validateKubeAPIRateLimit(retval.ctrlConfig); err != nil {
		return retval, err
	}

	retval.ctrlConfig.EntryIDPrefix = addDotSuffix(retval.ctrlConfig.EntryIDPrefix)

	printCleanup := "<unset>"
	if retval.ctrlConfig.EntryIDPrefixCleanup != nil {
		printCleanup = *retval.ctrlConfig.EntryIDPrefixCleanup
		*retval.ctrlConfig.EntryIDPrefixCleanup = addDotSuffix(*retval.ctrlConfig.EntryIDPrefixCleanup)
		if retval.ctrlConfig.EntryIDPrefix != "" && retval.ctrlConfig.EntryIDPrefix == *retval.ctrlConfig.EntryIDPrefixCleanup {
			return retval, errors.New("if entryIDPrefixCleanup is specified, it can not be the same value as entryIDPrefix")
		}
	}

	setupLog.Info("Config loaded",
		"cluster name", retval.ctrlConfig.ClusterName,
		"cluster domain", retval.ctrlConfig.ClusterDomain,
		"trust domain", retval.ctrlConfig.TrustDomain,
		"ignore namespaces", retval.ctrlConfig.IgnoreNamespaces,
		"gc interval", retval.ctrlConfig.GCInterval,
		"spire server socket path", retval.ctrlConfig.SPIREServerSocketPath,
		"spire server address", retval.ctrlConfig.SPIREServerAddress,
		"class name", retval.ctrlConfig.ClassName,
		"handle crs without class name", retval.ctrlConfig.WatchClassless,
		"filter ClusterSPIFFEID cache by class name", retval.ctrlConfig.FilterByClassName,
		"reconcile ClusterSPIFFEIDs", retval.reconcile.ClusterSPIFFEIDs,
		"reconcile ClusterFederatedTrustDomains", retval.reconcile.ClusterFederatedTrustDomains,
		"reconcile ClusterStaticEntries", retval.reconcile.ClusterStaticEntries,
		"entryIDPrefix", retval.ctrlConfig.EntryIDPrefix,
		"entryIDPrefixCleanup", printCleanup)

	switch {
	case retval.ctrlConfig.TrustDomain == "":
		setupLog.Error(nil, "trust domain is required configuration")
		return retval, errors.New("trust domain is required configuration")
	case retval.ctrlConfig.ClusterName == "":
		return retval, errors.New("cluster name is required configuration")
	case retval.ctrlConfig.ValidatingWebhookConfigurationName == "":
		return retval, errors.New("validating webhook configuration name is required configuration")
	case retval.ctrlConfig.FilterByClassName && retval.ctrlConfig.ClassName == "":
		return retval, errors.New("filterByClassName requires className to be set")
	case retval.ctrlConfig.ControllerManagerConfigurationSpec.Webhook.CertDir != "":
		setupLog.Info("certDir configuration is ignored", "certDir", retval.ctrlConfig.ControllerManagerConfigurationSpec.Webhook.CertDir)
	}

	return retval, nil
}

func dialSPIREServer(ctx context.Context, ctrlConfig spirev1alpha1.ControllerManagerConfig, trustDomain spiffeid.TrustDomain) (spireapi.Client, error) {
	if ctrlConfig.SPIREServerAddress != "" {
		setupLog.Info("Dialing SPIRE Server address", "address", ctrlConfig.SPIREServerAddress)
		return spireapi.DialAddress(ctx, ctrlConfig.SPIREServerAddress, trustDomain, ctrlConfig.WorkloadAPIAddr, ctrlConfig.Grpc)
	}

	setupLog.Info("Dialing SPIRE Server socket")
	return spireapi.DialSocket(ctrlConfig.SPIREServerSocketPath, ctrlConfig.Grpc)
}

// validateKubeAPIRateLimit checks the optional client-side rate limit
// settings. Leaving both unset keeps client-side rate limiting disabled,
// which is the controller-runtime default.
func validateKubeAPIRateLimit(ctrlConfig spirev1alpha1.ControllerManagerConfig) error {
	if ctrlConfig.KubeAPIQPS < 0 {
		return errors.New("kubeAPIQPS must not be negative; leave it unset to disable client-side rate limiting")
	}
	if ctrlConfig.KubeAPIBurst < 0 {
		return errors.New("kubeAPIBurst must not be negative")
	}
	if ctrlConfig.KubeAPIBurst > 0 && ctrlConfig.KubeAPIQPS == 0 {
		return errors.New("kubeAPIBurst requires kubeAPIQPS to be set")
	}
	return nil
}

// applyKubeAPIRateLimit enables client-side rate limiting on the given
// Kubernetes client configuration when qps is positive. Otherwise the
// configuration is left as is.
func applyKubeAPIRateLimit(cfg *rest.Config, qps float32, burst int) {
	if qps <= 0 {
		return
	}
	cfg.QPS = qps
	cfg.Burst = burst
}

func run(mainConfig Config) (err error) {
	webhookEnabled := os.Getenv("ENABLE_WEBHOOKS") != "false"

	trustDomain, err := spiffeid.TrustDomainFromString(mainConfig.ctrlConfig.TrustDomain)
	if err != nil {
		setupLog.Error(err, "invalid trust domain name")
		return err
	}

	ctx := ctrl.SetupSignalHandler()

	spireClient, err := dialSPIREServer(ctx, mainConfig.ctrlConfig, trustDomain)
	if err != nil {
		setupLog.Error(err, "unable to dial SPIRE Server")
		return err
	}
	defer spireClient.Close()

	// It's unfortunate that we have to keep credentials on disk so that the
	// manager can load them. Webhook server credentials are stored in a single
	// file to keep rotation simple.
	// TODO: upstream a change to the WebhookServer so it can use callbacks to
	// obtain the certificates so we don't have to touch disk.
	var webhookManager *webhookmanager.Manager
	if webhookEnabled {
		webhookTLSConfig, err := tlspolicy.TLSConfig(mainConfig.ctrlConfig.TLSConfig, setupLog.WithName("tlsConfig"))
		if err != nil {
			setupLog.Error(err, "failed to configure webhook TLS")
			return err
		}

		const keyPairName = "keypair.pem"
		certDir, err := os.MkdirTemp("", "spire-controller-manager-")
		if err != nil {
			setupLog.Error(err, "failed to create temporary cert directory")
			return err
		}
		defer func() {
			if err := os.RemoveAll(certDir); err != nil {
				setupLog.Error(err, "failed to remove temporary cert directory", "certDir", certDir)
				os.Exit(1)
			}
		}()
		mainConfig.options.WebhookServer = webhook.NewServer(webhook.Options{
			CertDir:  certDir,
			CertName: keyPairName,
			KeyName:  keyPairName,
			TLSOpts: []func(*tls.Config){
				func(s *tls.Config) {
					s.MinVersion = webhookTLSConfig.MinVersion
					if len(webhookTLSConfig.CipherSuites) > 0 {
						s.CipherSuites = webhookTLSConfig.CipherSuites
					}
					if len(webhookTLSConfig.CurvePreferences) > 0 {
						s.CurvePreferences = webhookTLSConfig.CurvePreferences
					}
				},
			},
		})
		// We need a direct client to query and patch up the webhook. We can't use
		// the controller runtime client for this because we can't start the manager
		// without the webhook credentials being in place, and the webhook credentials
		// need the DNS name of the webhook service from the configuration.
		config, err := rest.InClusterConfig()
		if err != nil {
			setupLog.Error(err, "failed to get in cluster configuration")
			return err
		}
		// creates the clientset
		clientset, err := kubernetes.NewForConfig(config)
		if err != nil {
			setupLog.Error(err, "failed to create an API client")
			return err
		}

		webhookManager = webhookmanager.New(webhookmanager.Config{
			ID:            spiffeid.RequireFromPath(trustDomain, "/spire-controller-manager-webhook"),
			KeyPairPath:   filepath.Join(certDir, keyPairName),
			WebhookName:   mainConfig.ctrlConfig.ValidatingWebhookConfigurationName,
			WebhookClient: clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
			SVIDClient:    spireClient,
			BundleClient:  spireClient,
		})

		if err := webhookManager.Init(ctx); err != nil {
			setupLog.Error(err, "failed to mint initial webhook certificate")
			return err
		}
	}

	clusterSPIFFEIDLabels := clusterSPIFFEIDCacheLabels(mainConfig.ctrlConfig)
	if len(clusterSPIFFEIDLabels) > 0 {
		mainConfig.options.Cache.ByObject = map[client.Object]cache.ByObject{
			&spirev1alpha1.ClusterSPIFFEID{}: {
				Label: labels.SelectorFromSet(clusterSPIFFEIDLabels),
			},
		}
	}

	restConfig := ctrl.GetConfigOrDie()
	applyKubeAPIRateLimit(restConfig, mainConfig.ctrlConfig.KubeAPIQPS, mainConfig.ctrlConfig.KubeAPIBurst)

	mgr, err := ctrl.NewManager(restConfig, mainConfig.options)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		return err
	}

	var entryReconciler reconciler.Reconciler
	if mainConfig.reconcile.ClusterSPIFFEIDs || mainConfig.reconcile.ClusterStaticEntries {
		entryReconciler = spireentry.Reconciler(spireentry.ReconcilerConfig{
			TrustDomain:            trustDomain,
			ClusterName:            mainConfig.ctrlConfig.ClusterName,
			ClusterDomain:          mainConfig.ctrlConfig.ClusterDomain,
			K8sClient:              mgr.GetClient(),
			EntryClient:            spireClient,
			IgnoreNamespaces:       mainConfig.ignoreNamespacesRegex,
			GCInterval:             mainConfig.ctrlConfig.GCInterval,
			ClassName:              mainConfig.ctrlConfig.ClassName,
			WatchClassless:         mainConfig.ctrlConfig.WatchClassless,
			ParentIDTemplate:       mainConfig.parentIDTemplate,
			Reconcile:              mainConfig.reconcile,
			EntryIDPrefix:          mainConfig.ctrlConfig.EntryIDPrefix,
			EntryIDPrefixCleanup:   mainConfig.ctrlConfig.EntryIDPrefixCleanup,
			EnableEntryRenderCache: mainConfig.ctrlConfig.EnableEntryRenderCache,
			EntryRenderCacheSize:   mainConfig.ctrlConfig.EntryRenderCacheSize,
		})
	}

	var federationRelationshipReconciler reconciler.Reconciler
	if mainConfig.reconcile.ClusterFederatedTrustDomains {
		federationRelationshipReconciler = spirefederationrelationship.Reconciler(spirefederationrelationship.ReconcilerConfig{
			K8sClient:         mgr.GetClient(),
			TrustDomainClient: spireClient,
			GCInterval:        mainConfig.ctrlConfig.GCInterval,
			ClassName:         mainConfig.ctrlConfig.ClassName,
			WatchClassless:    mainConfig.ctrlConfig.WatchClassless,
		})
		if err = (&controller.ClusterFederatedTrustDomainReconciler{
			Client:    mgr.GetClient(),
			Scheme:    mgr.GetScheme(),
			Triggerer: federationRelationshipReconciler,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ClusterFederatedTrustDomain")
			return err
		}
	}

	if mainConfig.reconcile.ClusterSPIFFEIDs {
		if err = (&controller.ClusterSPIFFEIDReconciler{
			Client:    mgr.GetClient(),
			Scheme:    mgr.GetScheme(),
			Triggerer: entryReconciler,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ClusterSPIFFEID")
			return err
		}
	}
	if mainConfig.reconcile.ClusterStaticEntries {
		if err = (&controller.ClusterStaticEntryReconciler{
			Client:    mgr.GetClient(),
			Scheme:    mgr.GetScheme(),
			Triggerer: entryReconciler,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ClusterStaticEntry")
			return err
		}
	}
	if webhookEnabled {
		if err = (&spirev1alpha1.ClusterFederatedTrustDomain{}).SetupWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ClusterFederatedTrustDomain")
			return err
		}
		if err = (&spirev1alpha1.ClusterSPIFFEID{}).SetupWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ClusterSPIFFEID")
			return err
		}
	}
	//+kubebuilder:scaffold:builder

	if mainConfig.reconcile.ClusterSPIFFEIDs {
		if err = (&controller.PodReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			Triggerer:        entryReconciler,
			IgnoreNamespaces: mainConfig.ignoreNamespacesRegex,
		}).SetupWithManager(ctx, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Pod")
			return err
		}
		if err = (&controller.EndpointSliceReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			Triggerer:        entryReconciler,
			IgnoreNamespaces: mainConfig.ignoreNamespacesRegex,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "EndpointSlice")
			return err
		}
	}

	if entryReconciler != nil {
		if err = mgr.Add(manager.RunnableFunc(entryReconciler.Run)); err != nil {
			setupLog.Error(err, "unable to manage entry reconciler")
			return err
		}
	}

	if federationRelationshipReconciler != nil {
		if err = mgr.Add(manager.RunnableFunc(federationRelationshipReconciler.Run)); err != nil {
			setupLog.Error(err, "unable to manage federation relationship reconciler")
			return err
		}
	}

	if webhookManager != nil {
		if err = mgr.Add(webhookManager); err != nil {
			setupLog.Error(err, "unable to manage webhook")
			return err
		}
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		return err
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		return err
	}

	return nil
}

func staticRun(mainConfig Config) (err error) {
	var wg sync.WaitGroup
	if mainConfig.reconcile.ClusterFederatedTrustDomains {
		wg.Add(1)
	}
	if mainConfig.reconcile.ClusterStaticEntries {
		wg.Add(1)
	}
	trustDomain, err := spiffeid.TrustDomainFromString(mainConfig.ctrlConfig.TrustDomain)
	if err != nil {
		setupLog.Error(err, "invalid trust domain name")
		return err
	}

	ctx := ctrl.SetupSignalHandler()

	spireClient, err := dialSPIREServer(ctx, mainConfig.ctrlConfig, trustDomain)
	if err != nil {
		setupLog.Error(err, "unable to dial SPIRE Server")
		return err
	}
	defer spireClient.Close()

	mgr, err := ctrl.NewManager(&rest.Config{}, mainConfig.options)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		return err
	}
	if mainConfig.reconcile.ClusterStaticEntries {
		entryReconciler := spireentry.Reconciler(spireentry.ReconcilerConfig{
			TrustDomain:              trustDomain,
			ClusterName:              mainConfig.ctrlConfig.ClusterName,
			ClusterDomain:            mainConfig.ctrlConfig.ClusterDomain,
			K8sClient:                nil,
			EntryClient:              spireClient,
			IgnoreNamespaces:         mainConfig.ignoreNamespacesRegex,
			GCInterval:               mainConfig.ctrlConfig.GCInterval,
			ClassName:                mainConfig.ctrlConfig.ClassName,
			WatchClassless:           mainConfig.ctrlConfig.WatchClassless,
			ParentIDTemplate:         mainConfig.parentIDTemplate,
			Reconcile:                mainConfig.reconcile,
			EntryIDPrefix:            mainConfig.ctrlConfig.EntryIDPrefix,
			EntryIDPrefixCleanup:     mainConfig.ctrlConfig.EntryIDPrefixCleanup,
			StaticManifestPath:       mainConfig.ctrlConfig.StaticManifestPath,
			ExpandEnvStaticManifests: mainConfig.ctrlConfig.ExpandEnvStaticManifests,
			EnableEntryRenderCache:   mainConfig.ctrlConfig.EnableEntryRenderCache,
			EntryRenderCacheSize:     mainConfig.ctrlConfig.EntryRenderCacheSize,
		})
		go func() {
			err := entryReconciler.Run(ctx)
			if err != nil {
				setupLog.Error(err, "failure starting entry reconciler", "controller", "ClusterStaticEntry")
			}
			wg.Done()
		}()
	}
	if mainConfig.reconcile.ClusterFederatedTrustDomains {
		federationRelationshipReconciler := spirefederationrelationship.Reconciler(spirefederationrelationship.ReconcilerConfig{
			K8sClient:                nil,
			TrustDomainClient:        spireClient,
			GCInterval:               mainConfig.ctrlConfig.GCInterval,
			ClassName:                mainConfig.ctrlConfig.ClassName,
			WatchClassless:           mainConfig.ctrlConfig.WatchClassless,
			StaticManifestPath:       mainConfig.ctrlConfig.StaticManifestPath,
			ExpandEnvStaticManifests: mainConfig.ctrlConfig.ExpandEnvStaticManifests,
		})
		go func() {
			err := federationRelationshipReconciler.Run(ctx)
			if err != nil {
				setupLog.Error(err, "failure starting federation relationship reconciler", "controller", "ClusterFederatedTrustDomain")
			}
			wg.Done()
		}()
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		return err
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		return err
	}

	// The reconcilers run until the context is canceled. Wait for them to
	// finish before returning.
	wg.Wait()

	return nil
}

func autoDetectClusterDomain() (string, error) {
	cname, err := net.LookupCNAME(k8sDefaultService)
	if err != nil {
		return "", fmt.Errorf("unable to lookup CNAME: %w", err)
	}

	clusterDomain, err := parseClusterDomainCNAME(cname)
	if err != nil {
		return "", fmt.Errorf("unable to parse CNAME \"%s\": %w", cname, err)
	}

	return clusterDomain, nil
}

func parseClusterDomainCNAME(cname string) (string, error) {
	clusterDomain := strings.TrimPrefix(cname, k8sDefaultService+".")
	if clusterDomain == cname {
		return "", errors.New("CNAME did not have expected prefix")
	}

	// Trim off optional trailing dot
	clusterDomain = strings.TrimSuffix(clusterDomain, ".")
	if clusterDomain == "" {
		return "", errors.New("CNAME did not have a cluster domain")
	}

	return clusterDomain, nil
}

func setLogger(opts *zap.Options, logLevel string, logEncoding string) error {
	if logLevel != "" && opts.Level == nil {
		zapLogLevel, err := getLogLevel(logLevel)
		if err != nil {
			return fmt.Errorf("unable to parse log level: %w", err)
		}
		opts.Level = zapLogLevel
	}
	if logEncoding != "" && opts.Encoder == nil {
		switch logEncoding {
		case "console":
			zap.ConsoleEncoder(opts.EncoderConfigOptions...)(opts)
		case "json":
			zap.JSONEncoder(opts.EncoderConfigOptions...)(opts)
		default:
			return fmt.Errorf("unrecognized log encoding: %s", logEncoding)
		}
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(opts)))

	return nil
}

func getLogLevel(logLevel string) (zapcore.Level, error) {
	switch strings.ToLower(logLevel) {
	case "debug":
		return zapcore.DebugLevel, nil
	case "warn":
		return zapcore.WarnLevel, nil
	case "error":
		return zapcore.ErrorLevel, nil
	case "info":
		return zapcore.InfoLevel, nil
	default:
		return zapcore.InfoLevel, fmt.Errorf("invalid log level: %q", logLevel)
	}
}
