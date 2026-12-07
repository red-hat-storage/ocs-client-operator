/*
Copyright 2023 Red Hat OpenShift Data Foundation.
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

package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	// The embed package is required for the prometheus rule files
	_ "embed"

	"github.com/red-hat-storage/ocs-client-operator/api/v1alpha1"
	"github.com/red-hat-storage/ocs-client-operator/internal/controller/alert"
	"github.com/red-hat-storage/ocs-client-operator/pkg/console"
	"github.com/red-hat-storage/ocs-client-operator/pkg/templates"
	"github.com/red-hat-storage/ocs-client-operator/pkg/utils"

	csiopv1 "github.com/ceph/ceph-csi-operator/api/v1"
	"github.com/go-logr/logr"
	snapapi "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	configv1 "github.com/openshift/api/config/v1"
	secv1 "github.com/openshift/api/security/v1"
	opv1a1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	ramenv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	ocstlsv1 "github.com/red-hat-storage/ocs-tls-profiles/api/v1"
	admrv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/version"
	k8sYAML "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	//go:embed pvc-rules.yaml
	pvcPrometheusRules string
	//go:embed client-alert-rules.yaml
	clientAlertPrometheusRules  string
	subPackageIndexerRegistered bool
)

const (
	operatorConfigMapName = "ocs-client-operator-config"
	// ClusterVersionName is the name of the ClusterVersion object in the
	// openshift cluster.
	clusterVersionName                = "version"
	disableVersionChecksKey           = "disableVersionChecks"
	disableInstallPlanAutoApprovalKey = "disableInstallPlanAutoApproval"
	subscriptionLabelKey              = "managed-by"
	subscriptionLabelValue            = "webhook.subscription.ocs.openshift.io"
	generateRbdOMapInfoKey            = "generateRbdOMapInfo"
	enableRbdDriverKey                = "enableRbdDriver"
	enableCephFsDriverKey             = "enableCephFsDriver"
	enableNfsDriverKey                = "enableNfsDriver"
	enableNvmeofDriverKey             = "enableNvmeofDriver"

	// AlertPollIntervalKey is the ConfigMap key for the client alert polling interval.
	AlertPollIntervalKey = "alertPollInterval"

	operatorConfigMapFinalizer = "ocs-client-operator.ocs.openshift.io/storageused"
	subPackageIndexName        = "index:subscriptionPackage"
	csiImagesConfigMapLabel    = "ocs.openshift.io/csi-images-version"
	cniNetworksAnnotationKey   = "k8s.v1.cni.cncf.io/networks"

	// disableS3EndpointProxyKey, if true, disables deploying the s3 endpoint reverse proxy for the local/internal client.
	disableS3EndpointProxyKey    = "disableS3EndpointProxy"
	s3EndpointsConfigMapLabelKey = "ocs.openshift.io/hub-s3-endpoints"

	// nginx proxy config key pattern per client: proxy-<clientuid>.conf (all locations for this client in one key).
	nginxProxyConfigKeyFmt = "proxy-%s.conf"

	// default system CA bundle used by nginx for TLS verification.
	defaultCertsPath = "/etc/pki/tls/certs/ca-bundle.crt"
	// optional Secret for custom CA certs; keys are "<clientuid>-<exposeas>.crt".
	s3EndpointCASecretName  = "ocs-client-operator-console-s3-endpoint-ca-certs"
	s3EndpointCertKeySuffix = ".crt"
	// mount path for custom CA secret in the console pod.
	s3EndpointCertsMountPath = "/etc/ssl/certs/s3-endpoint-ca-certs"

	pvDriverIndexName  = "index:persistentVolumeDriver"
	vscDriverIndexName = "index:volumeSnapshotContentDriver"

	ibmZCpuArch         = "s390x"
	ibmZCpuAdjustFactor = 0.2
)

// ConfigMapData value from the provider that contains the s3 endpoint info (key is the unique identifier, using which the endpoint is exposed).
type s3EndpointConfig struct {
	EndpointURL string `json:"endpointUrl"`
}

// OperatorConfigMapReconciler reconciles a ClusterVersion object
type OperatorConfigMapReconciler struct {
	client.Client
	OperatorNamespace       string
	ConsolePort             int32
	Scheme                  *runtime.Scheme
	AvailableCrds           map[string]bool
	TlsProfile              *ocstlsv1.TLSProfile
	UpdateAlertPollInterval func(time.Duration)

	log                 logr.Logger
	ctx                 context.Context
	operatorConfigMap   *corev1.ConfigMap
	consoleDeployment   *appsv1.Deployment
	subscriptionChannel string
}

// SetupWithManager sets up the controller with the Manager.
func (c *OperatorConfigMapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	if err := addSubscriptionPackageIndexer(ctx, mgr); err != nil {
		return err
	}

	// Index PVs by CSI driver name
	if err := mgr.GetCache().IndexField(ctx, &corev1.PersistentVolume{}, pvDriverIndexName, func(o client.Object) []string {
		pv := o.(*corev1.PersistentVolume)
		if pv != nil && pv.Spec.CSI != nil && pv.Spec.CSI.Driver != "" {
			return []string{pv.Spec.CSI.Driver}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("unable to set up FieldIndexer for persistent volume driver name: %v", err)
	}

	// Index VolumeSnapshotContent by CSI driver name
	if err := mgr.GetCache().IndexField(ctx, &snapapi.VolumeSnapshotContent{}, vscDriverIndexName, func(o client.Object) []string {
		vsc := o.(*snapapi.VolumeSnapshotContent)
		if vsc != nil && vsc.Spec.Driver != "" {
			return []string{vsc.Spec.Driver}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("unable to set up FieldIndexer for volume snapshot content driver name: %v", err)
	}

	clusterVersionPredicates := builder.WithPredicates(
		predicate.GenerationChangedPredicate{},
	)

	configMapPredicates := builder.WithPredicates(
		predicate.NewPredicateFuncs(
			func(obj client.Object) bool {
				if obj.GetNamespace() != c.OperatorNamespace {
					return false
				}

				if obj.GetName() == operatorConfigMapName || obj.GetName() == utils.OpenShiftServiceCAConfigMapName {
					return true
				}

				labels := obj.GetLabels()
				return labels != nil && labels[s3EndpointsConfigMapLabelKey] == strconv.FormatBool(true)
			},
		),
	)
	// Reconcile the OperatorConfigMap object when the cluster's version object is updated
	enqueueConfigMapRequest := handler.EnqueueRequestsFromMapFunc(
		func(_ context.Context, _ client.Object) []reconcile.Request {
			return []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Name:      operatorConfigMapName,
					Namespace: c.OperatorNamespace,
				},
			}}
		},
	)

	subscriptionPredicates := builder.WithPredicates(
		predicate.NewPredicateFuncs(
			func(client client.Object) bool {
				return client.GetNamespace() == c.OperatorNamespace
			},
		),
		predicate.LabelChangedPredicate{},
	)

	webhookPredicates := builder.WithPredicates(
		predicate.NewPredicateFuncs(
			func(client client.Object) bool {
				return client.GetName() == templates.SubscriptionWebhookName
			},
		),
	)

	servicePredicate := builder.WithPredicates(
		predicate.NewPredicateFuncs(
			func(obj client.Object) bool {
				return obj.GetNamespace() == c.OperatorNamespace && obj.GetName() == templates.WebhookServiceName
			},
		),
	)

	serviceMonitorPredicate := builder.WithPredicates(
		predicate.NewPredicateFuncs(
			func(obj client.Object) bool {
				return obj.GetNamespace() == c.OperatorNamespace && obj.GetName() == templates.OperatorServiceMonitorName
			},
		),
	)

	s3EndpointCASecretPredicates := builder.WithPredicates(
		predicate.NewPredicateFuncs(
			func(obj client.Object) bool {
				return obj.GetNamespace() == c.OperatorNamespace && obj.GetName() == s3EndpointCASecretName
			},
		),
	)

	storageClientStatusPredicate := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			oldObj := e.ObjectOld.(*v1alpha1.StorageClient)
			newObj := e.ObjectNew.(*v1alpha1.StorageClient)
			return !reflect.DeepEqual(oldObj.Status, newObj.Status)
		},
	}

	generationChangePredicate := predicate.GenerationChangedPredicate{}

	enqueueOwnerConfigMapRequest := handler.EnqueueRequestForOwner(
		mgr.GetScheme(),
		mgr.GetRESTMapper(),
		&corev1.ConfigMap{},
		handler.OnlyControllerOwner(),
	)

	bldr := ctrl.NewControllerManagedBy(mgr).
		Named("OperatorConfigMapReconciler").
		Watches(
			&corev1.ConfigMap{},
			enqueueConfigMapRequest,
			configMapPredicates,
		).
		Watches(
			&corev1.Service{},
			enqueueOwnerConfigMapRequest,
			servicePredicate,
		).
		Watches(
			&monitoringv1.ServiceMonitor{},
			enqueueOwnerConfigMapRequest,
			serviceMonitorPredicate,
		).
		Watches(
			&csiopv1.OperatorConfig{},
			enqueueOwnerConfigMapRequest,
			builder.WithPredicates(generationChangePredicate),
		).
		Watches(
			&csiopv1.Driver{},
			enqueueOwnerConfigMapRequest,
			builder.WithPredicates(generationChangePredicate),
		).
		Watches(&configv1.ClusterVersion{}, enqueueConfigMapRequest, clusterVersionPredicates).
		Watches(&opv1a1.Subscription{}, enqueueConfigMapRequest, subscriptionPredicates).
		Watches(
			&opv1a1.InstallPlan{},
			enqueueConfigMapRequest,
			builder.WithPredicates(
				utils.EventTypePredicate(
					true,
					false,
					false,
					false,
				),
			),
		).
		Watches(&admrv1.ValidatingWebhookConfiguration{}, enqueueConfigMapRequest, webhookPredicates).
		Watches(
			&v1alpha1.StorageClient{},
			enqueueConfigMapRequest,
			builder.WithPredicates(
				predicate.Or(
					predicate.AnnotationChangedPredicate{},
					storageClientStatusPredicate,
				),
			),
		).
		Watches(
			&corev1.Secret{},
			enqueueConfigMapRequest,
			s3EndpointCASecretPredicates,
		)

	return bldr.Complete(c)
}

//+kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions,verbs=get;list;watch
//+kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;list;watch
//+kubebuilder:rbac:groups="apps",resources=deployments/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups="",resources=configmaps/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=pods,verbs=list;watch;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,verbs=get;list;watch;create;patch;update;delete
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheusrules,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=console.openshift.io,resources=consoleplugins,verbs=*
//+kubebuilder:rbac:groups=operators.coreos.com,resources=subscriptions,verbs=get;list;watch;update;delete
//+kubebuilder:rbac:groups=operators.coreos.com,resources=installplans,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=operators.coreos.com,resources=clusterserviceversions,verbs=delete;list
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,verbs=get;list;update;create;watch;delete
//+kubebuilder:rbac:groups=csi.ceph.io,resources=operatorconfigs,verbs=get;list;update;create;watch;delete
//+kubebuilder:rbac:groups=csi.ceph.io,resources=drivers,verbs=get;list;update;create;watch;delete
//+kubebuilder:rbac:groups=config.openshift.io,resources=infrastructures,verbs=get;list;watch
//+kubebuilder:rbac:groups=ramendr.openshift.io,resources=drclusterconfigs,verbs=get;list;watch

// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (c *OperatorConfigMapReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	c.ctx = ctx
	c.log = log.FromContext(ctx, "OperatorConfigMap", req)
	c.log.Info("Reconciling OperatorConfigMap")

	c.operatorConfigMap = &corev1.ConfigMap{}
	c.operatorConfigMap.Name = req.Name
	c.operatorConfigMap.Namespace = req.Namespace
	if err := c.get(c.operatorConfigMap); err != nil {
		if kerrors.IsNotFound(err) {
			c.log.Info("Operator ConfigMap resource not found. Ignoring since object might be deleted.")
			return reconcile.Result{}, nil
		}
		c.log.Error(err, "failed to get the operator's configMap")
		return reconcile.Result{}, err
	}

	alertPollInterval := alert.DefaultPollInterval
	if val := c.operatorConfigMap.Data[AlertPollIntervalKey]; val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			alertPollInterval = d
		} else {
			c.log.Error(err, "failed to parse alertPollInterval, using default", "value", alertPollInterval)
		}
	}
	c.UpdateAlertPollInterval(alertPollInterval)

	storageClients := &v1alpha1.StorageClientList{}
	if err := c.list(storageClients); err != nil {
		c.log.Error(err, "failed to list StorageClients")
		return reconcile.Result{}, err
	}

	disableVersionChecks, err := strconv.ParseBool(cmp.Or(c.operatorConfigMap.Data[disableVersionChecksKey], "false"))
	if err != nil {
		c.log.Error(err, "failed to parse configmap key data", "key", disableVersionChecksKey)
	}
	if !disableVersionChecks {
		if c.subscriptionChannel, err = c.getDesiredSubscriptionChannel(storageClients); err != nil {
			return reconcile.Result{}, err
		}
	}

	if c.operatorConfigMap.GetDeletionTimestamp().IsZero() {

		//ensure finalizer
		if controllerutil.AddFinalizer(c.operatorConfigMap, operatorConfigMapFinalizer) {
			c.log.Info("finalizer missing on the operatorConfigMap resource, adding...")
			if err := c.Update(c.ctx, c.operatorConfigMap); err != nil {
				return ctrl.Result{}, err
			}
		}

		if disableVersionChecks {
			// delete the webhook if it exists
			whConfig := &admrv1.ValidatingWebhookConfiguration{}
			whConfig.Name = templates.SubscriptionWebhookName
			if err := c.get(whConfig); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			} else if whConfig.UID != "" {
				if err = c.delete(whConfig); err != nil {
					return ctrl.Result{}, err
				}
			}
		} else {
			if err := c.reconcileWebhookService(); err != nil {
				c.log.Error(err, "unable to reconcile webhook service")
				return ctrl.Result{}, err
			}

			if err := c.reconcileSubscriptionValidatingWebhook(); err != nil {
				c.log.Error(err, "unable to register subscription validating webhook")
				return ctrl.Result{}, err
			}
		}

		if err := c.reconcileCSIAddonsOperatorSubscription(); err != nil {
			c.log.Error(err, "unable to reconcile CSI Addons subscription")
			return ctrl.Result{}, err
		}

		if err := c.reconcileCephCSIOperatorSubscription(); err != nil {
			c.log.Error(err, "unable to reconcile Ceph CSI Operator subscription")
			return ctrl.Result{}, err
		}

		if err := c.reconcileODFSnapshotterSubscription(); err != nil {
			c.log.Error(err, "unable to reconcile ODF External Snapshotter Operator subscription")
			return ctrl.Result{}, err
		}

		if err := c.reconcileOCSTLSProfilesSubscription(); err != nil {
			c.log.Error(err, "unable to reconcile OCS TLS Profiles subscription")
			return ctrl.Result{}, err
		}

		//TODO: remove this in 5.2
		if err := c.manageRecipeSubscriptionOwnership(); err != nil {
			c.log.Error(err, "unable to remove recipe operator")
			return ctrl.Result{}, err
		}

		if c.shouldAutoApproveInstallPlans() {
			if err := c.reconcileInstallPlans(); err != nil {
				c.log.Error(err, "unable to reconcile InstallPlans")
				return ctrl.Result{}, err
			}
		}

		if err := c.ensureConsolePlugin(); err != nil {
			c.log.Error(err, "unable to deploy client console")
			return ctrl.Result{}, err
		}

		if err := c.reconcileDelegatedCSI(storageClients); err != nil {
			return ctrl.Result{}, err
		}

		desiredPrometheusRule := &monitoringv1.PrometheusRule{}
		if err := k8sYAML.NewYAMLOrJSONDecoder(bytes.NewBufferString(string(pvcPrometheusRules)), 1000).Decode(desiredPrometheusRule); err != nil {
			c.log.Error(err, "Unable to retrieve prometheus rules.", "prometheusRule", klog.KRef(desiredPrometheusRule.Namespace, desiredPrometheusRule.Name))
			return ctrl.Result{}, err
		}

		prometheusRule := &monitoringv1.PrometheusRule{}
		prometheusRule.SetName(desiredPrometheusRule.Name)
		prometheusRule.SetNamespace(c.OperatorNamespace)

		err = c.createOrUpdate(prometheusRule, func() error {
			prometheusRule.Spec = desiredPrometheusRule.Spec
			applyLabels(c.operatorConfigMap.Data["OCS_METRICS_LABELS"], &prometheusRule.ObjectMeta)
			return c.own(prometheusRule)
		})
		if err != nil {
			c.log.Error(err, "failed to create/update prometheus rules")
			return ctrl.Result{}, err
		}

		c.log.Info("prometheus rules deployed", "prometheusRule", klog.KRef(prometheusRule.Namespace, prometheusRule.Name))

		desiredClientAlertRule := &monitoringv1.PrometheusRule{}
		if err := k8sYAML.NewYAMLOrJSONDecoder(bytes.NewBufferString(string(clientAlertPrometheusRules)), 1000).Decode(desiredClientAlertRule); err != nil {
			c.log.Error(err, "Unable to retrieve client alert prometheus rules.", "prometheusRule", klog.KRef(desiredClientAlertRule.Namespace, desiredClientAlertRule.Name))
			return ctrl.Result{}, err
		}

		clientAlertRule := &monitoringv1.PrometheusRule{}
		clientAlertRule.SetName(desiredClientAlertRule.Name)
		clientAlertRule.SetNamespace(c.OperatorNamespace)

		err = c.createOrUpdate(clientAlertRule, func() error {
			clientAlertRule.Spec = desiredClientAlertRule.Spec
			applyLabels(c.operatorConfigMap.Data["OCS_METRICS_LABELS"], &clientAlertRule.ObjectMeta)
			return c.own(clientAlertRule)
		})
		if err != nil {
			c.log.Error(err, "failed to create/update client alert prometheus rules")
			return ctrl.Result{}, err
		}

		c.log.Info("client alert prometheus rules deployed", "prometheusRule", klog.KRef(clientAlertRule.Namespace, clientAlertRule.Name))

		if err := c.reconcileOperatorServiceMonitor(); err != nil {
			c.log.Error(err, "unable to reconcile operator ServiceMonitor")
			return ctrl.Result{}, err
		}

	} else {
		// deletion phase
		if err := c.deletionPhase(); err != nil {
			return ctrl.Result{}, err
		}

		//remove finalizer
		if controllerutil.RemoveFinalizer(c.operatorConfigMap, operatorConfigMapFinalizer) {
			if err := c.Update(c.ctx, c.operatorConfigMap); err != nil {
				return ctrl.Result{}, err
			}
			c.log.Info("finallizer removed successfully")
		}
	}
	return ctrl.Result{}, nil
}

func (c *OperatorConfigMapReconciler) reconcileOCSTLSProfilesSubscription() error {
	tlsProfilesSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "ocs-tls-profiles")
	if err != nil {
		return err
	}
	if c.subscriptionChannel != "" && c.subscriptionChannel != tlsProfilesSubscription.Spec.Channel {
		tlsProfilesSubscription.Spec.Channel = c.subscriptionChannel
		if err := c.update(tlsProfilesSubscription); err != nil {
			return fmt.Errorf("failed to update subscription channel of 'ocs-tls-profiles' to %v: %v", c.subscriptionChannel, err)
		}
	}
	return nil
}

func (c *OperatorConfigMapReconciler) shouldAutoApproveInstallPlans() bool {
	valueAsString, exist := c.operatorConfigMap.Data[disableInstallPlanAutoApprovalKey]
	if !exist {
		return true
	}

	disableInstallPlanAutoApproval, err := strconv.ParseBool(valueAsString)
	if err != nil {
		c.log.Error(err, "failed to parse configmap key data", "key", disableInstallPlanAutoApprovalKey)
		return true
	}

	return !disableInstallPlanAutoApproval
}

func (c *OperatorConfigMapReconciler) reconcileInstallPlans() error {
	approvePatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"approved":true}}`))
	installPlans := &opv1a1.InstallPlanList{}
	if err := c.list(installPlans, client.InNamespace(c.OperatorNamespace)); err != nil {
		return err
	}
	for idx := range installPlans.Items {
		installPlan := &installPlans.Items[idx]
		if installPlan.Spec.Approval == opv1a1.ApprovalManual && !installPlan.Spec.Approved {
			if installPlan.Status.Phase != opv1a1.InstallPlanPhaseRequiresApproval {
				return fmt.Errorf("installplan %s is not ready to be approved", installPlan.Name)
			} else if err := c.Patch(c.ctx, installPlan, approvePatch); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *OperatorConfigMapReconciler) shouldEnableDriver(driverKey string) bool {
	enableDriverVal, exists := c.operatorConfigMap.Data[driverKey]
	if !exists {
		return false
	}
	enableDriver, err := strconv.ParseBool(enableDriverVal)
	if err != nil {
		c.log.Error(err, "failed to parse configmap key data", "key", driverKey)
		return false
	}
	return enableDriver
}

// getTopologyLabels returns a map of topology labels from the storage clients status and if the
// storage clients status does not have any topology labels, it uses the configmap default values.
func (c *OperatorConfigMapReconciler) getTopologyLabels(storageClients *v1alpha1.StorageClientList) map[string]struct{} {
	topologyDomainLablesSet := map[string]struct{}{}

	// First, merge topology keys from StorageClient Status
	// Multiple storage clients hubs can have different topology keys
	for i := range storageClients.Items {
		storageClient := &storageClients.Items[i]
		if storageClient.Status.RbdDriverRequirements != nil {
			// if the topology domain labels value is not empty, it should be a list of labels
			// e.g. "region,zone"
			for _, label := range storageClient.Status.RbdDriverRequirements.TopologyDomainLabels {
				topologyDomainLablesSet[label] = struct{}{}
			}
		}
	}

	// If no topology labels from StorageClient status, use ConfigMap defaults
	if len(topologyDomainLablesSet) == 0 {
		if configMapTopologyLabels := c.operatorConfigMap.Data[utils.TopologyFailureDomainLabelsKey]; configMapTopologyLabels != "" {
			for label := range strings.SplitSeq(configMapTopologyLabels, ",") {
				label = strings.TrimSpace(label)
				if label != "" {
					topologyDomainLablesSet[label] = struct{}{}
				}
			}
		}
	}

	return topologyDomainLablesSet
}

// supportsRbdSnapshotMetadata reports whether the OpenShift version supports
// the RBD snapshot metadata sidecar, which is available from 4.23 and 5.0 onward.
func supportsRbdSnapshotMetadata(clusterVersion string) bool {
	platformVersion := version.MustParseGeneric(clusterVersion)
	return platformVersion.Major() >= 5 ||
		(platformVersion.Major() == 4 && platformVersion.Minor() >= 23)
}

func (c *OperatorConfigMapReconciler) reconcileDelegatedCSI(storageClients *v1alpha1.StorageClientList) error {
	// scc
	scc := &secv1.SecurityContextConstraints{}
	scc.Name = templates.SCCName
	if err := c.createOrUpdate(scc, func() error {
		templates.SetSecurityContextConstraintsDesiredState(scc, c.OperatorNamespace)
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile scc: %v", err)
	}

	// cluster version
	clusterVersion := &configv1.ClusterVersion{}
	clusterVersion.Name = clusterVersionName
	if err := c.get(clusterVersion); err != nil {
		return fmt.Errorf("failed to get cluster version: %v", err)
	}

	historyRecord := utils.Find(clusterVersion.Status.History, func(record *configv1.UpdateHistory) bool {
		return record.State == configv1.CompletedUpdate
	})
	if historyRecord == nil {
		return fmt.Errorf("unable to find the updated cluster version")
	}
	snapshotMetadataSupported := supportsRbdSnapshotMetadata(historyRecord.Version)

	isTnfCluster, err := c.checkIfTNFCluster()
	if err != nil {
		return err
	}

	cniNetworkAnnotationValue := ""
	topologyDomainLablesSet := c.getTopologyLabels(storageClients)

	for i := range storageClients.Items {
		storageClient := &storageClients.Items[i]
		annotations := storageClient.GetAnnotations()
		if annotationValue := annotations[cniNetworksAnnotationKey]; annotationValue != "" {
			if cniNetworkAnnotationValue != "" {
				return fmt.Errorf("only one client with CNI network annotation value is supported")
			}
			cniNetworkAnnotationValue = annotationValue
		}
	}

	// csi operator config
	cmName, err := c.getImageSetConfigMapName(historyRecord.Version)
	if err != nil {
		return fmt.Errorf("failed to get desired imageset configmap name: %v", err)
	}
	csiExtraArgs, err := buildContainerExtraArgs(c.TlsProfile)
	if err != nil {
		return err
	}

	csiOperatorConfig := &csiopv1.OperatorConfig{}
	csiOperatorConfig.Name = templates.CSIOperatorConfigName
	csiOperatorConfig.Namespace = c.OperatorNamespace
	if err := c.createOrUpdate(csiOperatorConfig, func() error {
		if err := c.own(csiOperatorConfig); err != nil {
			return fmt.Errorf("failed to own csi operator config: %v", err)
		}
		templates.CSIOperatorConfigSpec.DeepCopyInto(&csiOperatorConfig.Spec)
		driverSpecDefaults := csiOperatorConfig.Spec.DriverSpecDefaults
		if goruntime.GOARCH == ibmZCpuArch {
			adjustPluginCpuResourcesForIbmZ(&driverSpecDefaults.ControllerPlugin.Resources, ibmZCpuAdjustFactor)
			adjustPluginCpuResourcesForIbmZ(&driverSpecDefaults.NodePlugin.Resources, ibmZCpuAdjustFactor)
		}
		if isTnfCluster {
			templates.CSIOperatorTNFControllerPluginResourceSpec.DeepCopyInto(&driverSpecDefaults.ControllerPlugin.Resources)
			templates.CSIOperatorTNFNodePluginResourceSpec.DeepCopyInto(&driverSpecDefaults.NodePlugin.Resources)
		}
		driverSpecDefaults.ImageSet = &corev1.LocalObjectReference{Name: cmName}
		driverSpecDefaults.ClusterName = ptr.To(string(clusterVersion.Spec.ClusterID))
		if c.AvailableCrds[VolumeGroupSnapshotClassCrdName] {
			driverSpecDefaults.SnapshotPolicy = csiopv1.VolumeGroupSnapshotPolicy
		}
		if cniNetworkAnnotationValue != "" {
			if driverSpecDefaults.ControllerPlugin.Annotations == nil {
				driverSpecDefaults.ControllerPlugin.Annotations = map[string]string{}
			}
			driverSpecDefaults.ControllerPlugin.Annotations[cniNetworksAnnotationKey] = cniNetworkAnnotationValue
		}
		if len(topologyDomainLablesSet) > 0 {
			driverSpecDefaults.NodePlugin.Topology = &csiopv1.TopologySpec{
				DomainLabels: slices.Collect(maps.Keys(topologyDomainLablesSet)),
			}
		}
		driverSpecDefaults.GenerateOMapInfo = ptr.To(c.shouldGenerateRBDOmapInfo())
		if len(csiExtraArgs) > 0 {
			driverSpecDefaults.ControllerPlugin.ContainerExtraArgs = csiExtraArgs
			driverSpecDefaults.NodePlugin.ContainerExtraArgs = csiExtraArgs
		}
		driverSpecDefaults.EnableFencing = ptr.To(!c.shouldDisableAutoFencing())
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile csi operator config: %v", err)
	}

	enableRbdDriver := c.shouldEnableDriver(enableRbdDriverKey)
	enableCephFsDriver := c.shouldEnableDriver(enableCephFsDriverKey)
	enableNfsDriver := c.shouldEnableDriver(enableNfsDriverKey)
	enableNvmeofDriver := c.shouldEnableDriver(enableNvmeofDriverKey)

	var useHostNetForRbdCtrlPlugin, useHostNetForCephFsCtrlPlugin, useHostNetForNfsCtrlPlugin, useHostNetForNvmeofCtrlPlugin bool

	// if the storage client status has the driver requirements info, then it has higher precedence than the configmap.
	for i := range storageClients.Items {
		if storageClients.Items[i].Status.RbdDriverRequirements != nil {
			enableRbdDriver = true
			if useHostNetwork := storageClients.Items[i].Status.RbdDriverRequirements.CtrlPluginHostNetwork; useHostNetwork != nil {
				useHostNetForRbdCtrlPlugin = useHostNetForRbdCtrlPlugin || ptr.Deref(useHostNetwork, false)
			}
		}
		if storageClients.Items[i].Status.CephFsDriverRequirements != nil {
			enableCephFsDriver = true
			if useHostNetwork := storageClients.Items[i].Status.CephFsDriverRequirements.CtrlPluginHostNetwork; useHostNetwork != nil {
				useHostNetForCephFsCtrlPlugin = useHostNetForCephFsCtrlPlugin || ptr.Deref(useHostNetwork, false)
			}
		}
		if storageClients.Items[i].Status.NfsDriverRequirements != nil {
			enableNfsDriver = true
			if useHostNetwork := storageClients.Items[i].Status.NfsDriverRequirements.CtrlPluginHostNetwork; useHostNetwork != nil {
				useHostNetForNfsCtrlPlugin = useHostNetForNfsCtrlPlugin || ptr.Deref(useHostNetwork, false)
			}
		}
		if storageClients.Items[i].Status.NvmeofDriverRequirements != nil {
			enableNvmeofDriver = true
			if useHostNetwork := storageClients.Items[i].Status.NvmeofDriverRequirements.CtrlPluginHostNetwork; useHostNetwork != nil {
				useHostNetForNvmeofCtrlPlugin = useHostNetForNvmeofCtrlPlugin || ptr.Deref(useHostNetwork, false)
			}
		}
	}

	// ceph rbd driver config
	if enableRbdDriver {
		rbdDriver := &csiopv1.Driver{}
		rbdDriver.Name = templates.RBDDriverName
		rbdDriver.Namespace = c.OperatorNamespace
		if err := c.createOrUpdate(rbdDriver, func() error {
			if err := c.own(rbdDriver); err != nil {
				return fmt.Errorf("failed to own csi rbd driver: %v", err)
			}
			if rbdDriver.Spec.ControllerPlugin == nil {
				rbdDriver.Spec.ControllerPlugin = &csiopv1.ControllerPluginSpec{}
			}
			rbdDriver.Spec.ControllerPlugin.HostNetwork = ptr.To(useHostNetForRbdCtrlPlugin)
			if snapshotMetadataSupported {
				templates.InjectSnapshotMetadataTLSVolume(rbdDriver.Spec.ControllerPlugin)
			}
			// enabling csi-addons volume health reporting by default for the CephRBD node plugin
			utils.AddAnnotation(rbdDriver, templates.CSIAddonsVolumeConditionAnnotationKey, "true")
			return nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile rbd driver: %v", err)
		}
		if snapshotMetadataSupported {
			if err := c.reconcileRbdSMSService(); err != nil {
				return fmt.Errorf("failed to reconcile snapshot metadata service: %w", err)
			}
			if err := c.reconcileRbdSMSSpecConfigMap(); err != nil {
				return fmt.Errorf("failed to reconcile snapshot metadata spec ConfigMap: %w", err)
			}
		}
	}

	// ceph fs driver config
	if enableCephFsDriver {
		cephFsDriver := &csiopv1.Driver{}
		cephFsDriver.Name = templates.CephFsDriverName
		cephFsDriver.Namespace = c.OperatorNamespace
		if err := c.createOrUpdate(cephFsDriver, func() error {
			if err := c.own(cephFsDriver); err != nil {
				return fmt.Errorf("failed to own csi cephfs driver: %v", err)
			}
			if cephFsDriver.Spec.ControllerPlugin == nil {
				cephFsDriver.Spec.ControllerPlugin = &csiopv1.ControllerPluginSpec{}
			}
			cephFsDriver.Spec.ControllerPlugin.HostNetwork = ptr.To(useHostNetForCephFsCtrlPlugin)
			// enabling csi-addons volume health reporting by default for the CephFS node plugin
			utils.AddAnnotation(cephFsDriver, templates.CSIAddonsVolumeConditionAnnotationKey, "true")
			return nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile cephfs driver: %v", err)
		}
	}

	// nfs driver config
	nfsDriver := &csiopv1.Driver{}
	nfsDriver.Name = templates.NfsDriverName
	nfsDriver.Namespace = c.OperatorNamespace
	if enableNfsDriver {
		if err := c.createOrUpdate(nfsDriver, func() error {
			if err := c.own(nfsDriver); err != nil {
				return fmt.Errorf("failed to own csi nfs driver: %v", err)
			}
			if nfsDriver.Spec.ControllerPlugin == nil {
				nfsDriver.Spec.ControllerPlugin = &csiopv1.ControllerPluginSpec{}
			}
			nfsDriver.Spec.ControllerPlugin.HostNetwork = ptr.To(useHostNetForNfsCtrlPlugin)
			return nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile nfs driver: %v", err)
		}
	} else {
		if hasPvs, err := c.hasPersistentVolumesWithDriver(templates.NfsDriverName); err != nil {
			return fmt.Errorf("failed to check if NFS driver has PVs: %v", err)
		} else if hasPvs {
			c.log.Info("NFS driver has PVs, skipping deletion")
			return nil
		}
		if hasVscs, err := c.hasVolumeSnapshotContentsWithDriver(templates.NfsDriverName); err != nil {
			return fmt.Errorf("failed to check if NFS driver has volumesnapshotcontents: %v", err)
		} else if hasVscs {
			c.log.Info("NFS driver has volumesnapshotcontents, skipping deletion")
			return nil
		}
		if err := c.delete(nfsDriver); err != nil {
			return fmt.Errorf("failed to delete csi nfs driver: %v", err)
		}
	}

	// nvmeof driver config
	nvmeofDriver := &csiopv1.Driver{}
	nvmeofDriver.Name = templates.NvmeofDriverName
	nvmeofDriver.Namespace = c.OperatorNamespace
	if enableNvmeofDriver {
		if err := c.createOrUpdate(nvmeofDriver, func() error {
			if err := c.own(nvmeofDriver); err != nil {
				return fmt.Errorf("failed to own csi nvmeof driver: %v", err)
			}
			if nvmeofDriver.Spec.ControllerPlugin == nil {
				nvmeofDriver.Spec.ControllerPlugin = &csiopv1.ControllerPluginSpec{}
			}
			nvmeofDriver.Spec.ControllerPlugin.HostNetwork = ptr.To(useHostNetForNvmeofCtrlPlugin)
			nvmeofDriver.Spec.DeployCsiAddons = new(bool)
			return nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile nvmeof driver: %v", err)
		}
	} else {
		if hasPvs, err := c.hasPersistentVolumesWithDriver(templates.NvmeofDriverName); err != nil {
			return fmt.Errorf("failed to check if NVMeoF driver has PVs: %v", err)
		} else if hasPvs {
			c.log.Info("NVMeoF driver has PVs, skipping deletion")
			return nil
		}
		if hasVscs, err := c.hasVolumeSnapshotContentsWithDriver(templates.NvmeofDriverName); err != nil {
			return fmt.Errorf("failed to check if NVMeoF driver has volumesnapshotcontents: %v", err)
		} else if hasVscs {
			c.log.Info("NVMeoF driver has volumesnapshotcontents, skipping deletion")
			return nil
		}
		if err := c.delete(nvmeofDriver); err != nil {
			return fmt.Errorf("failed to delete csi nvmeof driver: %v", err)
		}
	}

	return nil
}

func (c *OperatorConfigMapReconciler) deletionPhase() error {
	clientsList := &v1alpha1.StorageClientList{}
	if err := c.list(clientsList, client.Limit(1)); err != nil {
		c.log.Error(err, "unable to verify StorageClients presence prior to removal of CSI resources")
		return err
	} else if len(clientsList.Items) != 0 {
		err = fmt.Errorf("failed to clean up resources: storage clients are present on the cluster")
		c.log.Error(err, "Waiting for all storageClients to be deleted.")
		return err
	}

	if err := c.deleteDelegatedCSI(); err != nil {
		return err
	}

	whConfig := &admrv1.ValidatingWebhookConfiguration{}
	whConfig.Name = templates.SubscriptionWebhookName
	if err := c.delete(whConfig); err != nil {
		c.log.Error(err, "failed to delete subscription webhook")
		return err
	}

	return nil
}

func (c *OperatorConfigMapReconciler) createOrUpdate(obj client.Object, f controllerutil.MutateFn) error {
	_, err := c.createOrUpdateWithResult(obj, f)
	return err
}

func (c *OperatorConfigMapReconciler) createOrUpdateWithResult(obj client.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	result, err := controllerutil.CreateOrUpdate(c.ctx, c.Client, obj, f)
	if err != nil {
		return result, err
	}
	c.log.Info("successfully created or updated", "operation", result, "name", obj.GetName())
	return result, nil
}

func (c *OperatorConfigMapReconciler) own(obj client.Object) error {
	return controllerutil.SetControllerReference(c.operatorConfigMap, obj, c.Client.Scheme())
}

// applyLabels adds labels to object meta, overwriting keys that are already defined.
func applyLabels(label string, t *metav1.ObjectMeta) {
	// Create a map to store the configuration
	promLabel := make(map[string]string)

	labels := strings.Split(label, "\n")
	// Loop through the lines and extract key-value pairs
	for _, line := range labels {
		if len(line) == 0 {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		promLabel[key] = value
	}

	t.Labels = promLabel
}

func (c *OperatorConfigMapReconciler) ensureConsolePlugin() error {
	c.consoleDeployment = &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      console.DeploymentName,
			Namespace: c.OperatorNamespace,
		},
	}

	err := c.get(c.consoleDeployment)
	if err != nil {
		c.log.Error(err, "failed to get the deployment for the console")
		return err
	}

	goTLS, err := utils.BuildServerTLSOpts(c.TlsProfile, "ocs.openshift.io", "client-console")
	if err != nil {
		return fmt.Errorf("invalid TLSProfile config for console nginx: %w", err)
	}
	ossl := ocstlsv1.OpenSSLConfigFrom(goTLS)

	nginxConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      console.NginxConfigMapName,
			Namespace: c.OperatorNamespace,
		},
	}
	nginxConfigMapResult, err := c.createOrUpdateWithResult(nginxConfigMap, func() error {
		desiredData, buildErr := c.buildDesiredNginxDataWithProxies(ossl)
		if buildErr != nil {
			return buildErr
		}
		nginxConfigMap.Data = desiredData
		return controllerutil.SetControllerReference(c.consoleDeployment, nginxConfigMap, c.Scheme)
	})
	if err != nil {
		c.log.Error(err, "failed to create nginx config map")
		return err
	}

	if nginxConfigMapResult == controllerutil.OperationResultCreated || nginxConfigMapResult == controllerutil.OperationResultUpdated {
		c.log.Info("nginx ConfigMap updated with new config, console pod will reload nginx automatically")
	}

	consoleService := console.GetService(c.ConsolePort, c.OperatorNamespace)

	err = c.createOrUpdate(consoleService, func() error {
		if err := controllerutil.SetControllerReference(c.consoleDeployment, consoleService, c.Scheme); err != nil {
			return err
		}
		console.GetService(c.ConsolePort, c.OperatorNamespace).DeepCopyInto(consoleService)
		return nil
	})

	if err != nil {
		c.log.Error(err, "failed to create/update service for console")
		return err
	}

	consolePlugin := console.GetConsolePlugin(c.ConsolePort, c.OperatorNamespace)
	err = c.createOrUpdate(consolePlugin, func() error {
		// preserve the resourceVersion of the consolePlugin
		resourceVersion := consolePlugin.ResourceVersion
		console.GetConsolePlugin(c.ConsolePort, c.OperatorNamespace).DeepCopyInto(consolePlugin)
		consolePlugin.ResourceVersion = resourceVersion
		return nil
	})

	if err != nil {
		c.log.Error(err, "failed to create/update consoleplugin")
		return err
	}

	return nil
}

func (c *OperatorConfigMapReconciler) buildDesiredNginxDataWithProxies(ossl *ocstlsv1.OpenSSLConfig) (map[string]string, error) {
	nginxConf, err := console.GenerateNginxRootConf(ossl)
	if err != nil {
		return nil, err
	}
	out := map[string]string{
		// Root config is mandatory for nginx to start. Proxy configs (per client) are optional.
		"nginx.conf": nginxConf,
	}

	if c.operatorConfigMap.Data != nil {
		if disableS3EndpointProxyValue, ok := c.operatorConfigMap.Data[disableS3EndpointProxyKey]; ok {
			disableS3EndpointProxy, err := strconv.ParseBool(disableS3EndpointProxyValue)
			if err != nil {
				return nil, fmt.Errorf("unsupported value under disableS3EndpointProxy key: %w", err)
			}
			if disableS3EndpointProxy {
				c.log.Info("s3 endpoint proxy disabled via operator ConfigMap", "key", disableS3EndpointProxyKey)
				return out, nil
			}
		}
	}

	err = c.computeDesiredProxyConfigByKey(out, ossl)
	return out, err
}

func (c *OperatorConfigMapReconciler) computeDesiredProxyConfigByKey(out map[string]string, ossl *ocstlsv1.OpenSSLConfig) error {
	extList := &corev1.ConfigMapList{}
	if err := c.list(extList,
		client.InNamespace(c.OperatorNamespace),
		client.MatchingLabels{s3EndpointsConfigMapLabelKey: strconv.FormatBool(true)},
	); err != nil {
		return fmt.Errorf("list s3 endpoints ConfigMaps: %w", err)
	}

	for i := range extList.Items {
		cm := &extList.Items[i]
		uniqueIdentifier := cm.Name
		configKey := fmt.Sprintf(nginxProxyConfigKeyFmt, uniqueIdentifier)
		endpoints, err := parseEndpointConfigs(cm.Data)
		if err != nil {
			return fmt.Errorf("parse endpoints ConfigMap %s: %w", client.ObjectKeyFromObject(cm), err)
		}
		content, err := c.buildS3EndpointProxyConfigForClient(uniqueIdentifier, endpoints, ossl)
		if err != nil {
			return err
		}
		if content != "" {
			out[configKey] = content
		}
	}
	return nil
}

func parseEndpointConfigs(data map[string]string) (map[string]s3EndpointConfig, error) {
	out := make(map[string]s3EndpointConfig, len(data))
	for exposeAs, rawCfg := range data {
		trimmedExposeAs := strings.TrimSpace(exposeAs)
		if trimmedExposeAs == "" || strings.TrimSpace(rawCfg) == "" {
			continue
		}

		cfg := s3EndpointConfig{}
		if err := json.Unmarshal([]byte(rawCfg), &cfg); err != nil {
			return nil, fmt.Errorf("decode endpoint config for key %q: %w", trimmedExposeAs, err)
		}
		out[trimmedExposeAs] = cfg
	}
	return out, nil
}

func (c *OperatorConfigMapReconciler) buildS3EndpointProxyConfigForClient(uniqueIdentifier string, endpoints map[string]s3EndpointConfig, ossl *ocstlsv1.OpenSSLConfig) (string, error) {
	if len(endpoints) == 0 {
		return "", nil
	}

	secret := &corev1.Secret{}
	secret.Namespace = c.OperatorNamespace
	secret.Name = s3EndpointCASecretName
	if err := c.get(secret); client.IgnoreNotFound(err) != nil {
		return "", fmt.Errorf("failed to get s3 endpoint CA secret %q: %w", s3EndpointCASecretName, err)
	}
	hasCustomCA := secret.UID != ""

	var sb strings.Builder
	exposeAsKeys := make([]string, 0, len(endpoints))
	for exposeAs := range endpoints {
		exposeAsKeys = append(exposeAsKeys, exposeAs)
	}
	// Processing endpoints in a fixed order so the generated nginx config "string" wouldn't change unless the actual endpoint data changed.
	// This avoids unnecessary ConfigMap updates and nginx reloads.
	sort.Strings(exposeAsKeys)
	for _, exposeAs := range exposeAsKeys {
		cfg := endpoints[exposeAs]
		endpointURL := strings.TrimSpace(cfg.EndpointURL)
		if endpointURL == "" {
			c.log.Info("skipping empty endpoint URL", "exposeAs", exposeAs)
			continue
		}

		parsed, err := url.Parse(endpointURL)
		if err != nil {
			c.log.Error(err, "skipping invalid endpoint URL", "url", endpointURL, "exposeAs", exposeAs)
			continue
		}

		if parsed.Scheme != "https" {
			c.log.Info("skipping non-HTTPS endpoint", "url", endpointURL, "exposeAs", exposeAs)
			continue
		}

		endpointHost := parsed.Host
		certsPath := defaultCertsPath
		certKey := uniqueIdentifier + "-" + exposeAs + s3EndpointCertKeySuffix
		if hasCustomCA {
			if _, ok := secret.Data[certKey]; ok {
				certsPath = s3EndpointCertsMountPath + "/" + certKey
			}
		}

		snippet, err := console.GetNginxProxyConf(
			uniqueIdentifier,
			exposeAs,
			endpointURL,
			endpointHost,
			certsPath,
			ossl,
		)
		if err != nil {
			return "", fmt.Errorf("failed to build proxy config for %q: %w", exposeAs, err)
		}
		sb.WriteString(snippet)
	}
	return sb.String(), nil
}

func (c *OperatorConfigMapReconciler) shouldGenerateRBDOmapInfo() bool {
	valAsString := strings.ToLower(c.operatorConfigMap.Data[generateRbdOMapInfoKey])
	return valAsString == strconv.FormatBool(true)
}

func (c *OperatorConfigMapReconciler) get(obj client.Object, opts ...client.GetOption) error {
	return c.Get(c.ctx, client.ObjectKeyFromObject(obj), obj, opts...)
}

func (c *OperatorConfigMapReconciler) reconcileSubscriptionValidatingWebhook() error {
	whConfig := &admrv1.ValidatingWebhookConfiguration{}
	whConfig.Name = templates.SubscriptionWebhookName

	// TODO (lgangava): after change to configmap controller, need to remove webhook during deletion
	err := c.createOrUpdate(whConfig, func() error {

		// openshift fills in the ca on finding this annotation
		whConfig.Annotations = map[string]string{
			"service.beta.openshift.io/inject-cabundle": "true",
		}

		var caBundle []byte
		if len(whConfig.Webhooks) == 0 {
			whConfig.Webhooks = make([]admrv1.ValidatingWebhook, 1)
		} else {
			// do not mutate CA bundle that was injected by openshift
			caBundle = whConfig.Webhooks[0].ClientConfig.CABundle
		}

		// webhook desired state
		wh := &whConfig.Webhooks[0]
		templates.SubscriptionValidatingWebhook.DeepCopyInto(wh)

		wh.Name = whConfig.Name
		// only send requests received from own namespace
		wh.NamespaceSelector = &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"kubernetes.io/metadata.name": c.OperatorNamespace,
			},
		}
		// only send resources matching the label
		wh.ObjectSelector = &metav1.LabelSelector{
			MatchLabels: map[string]string{
				subscriptionLabelKey: subscriptionLabelValue,
			},
		}
		// preserve the existing (injected) CA bundle if any
		wh.ClientConfig.CABundle = caBundle
		// send request to the service running in own namespace
		wh.ClientConfig.Service.Namespace = c.OperatorNamespace

		return nil
	})

	if err != nil {
		return err
	}

	c.log.Info("successfully registered validating webhook")
	return nil
}

func (c *OperatorConfigMapReconciler) reconcileCSIAddonsOperatorSubscription() error {
	addonsSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "odf-csi-addons-operator")
	if kerrors.IsNotFound(err) {
		addonsSubscription, err = getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "csi-addons")
	}
	if err != nil {
		return err
	}
	if c.subscriptionChannel != "" && c.subscriptionChannel != addonsSubscription.Spec.Channel {
		addonsSubscription.Spec.Channel = c.subscriptionChannel
		if err := c.update(addonsSubscription); err != nil {
			return fmt.Errorf("failed to update subscription channel of 'odf-csi-addons-operator' to %v: %v", c.subscriptionChannel, err)
		}
	}
	return nil
}

func (c *OperatorConfigMapReconciler) reconcileCephCSIOperatorSubscription() error {
	cephCsiOperatorSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "cephcsi-operator")
	if kerrors.IsNotFound(err) {
		cephCsiOperatorSubscription, err = getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "ceph-csi-operator")
	}
	if err != nil {
		return err
	}
	if c.subscriptionChannel != "" && c.subscriptionChannel != cephCsiOperatorSubscription.Spec.Channel {
		cephCsiOperatorSubscription.Spec.Channel = c.subscriptionChannel
		if err := c.update(cephCsiOperatorSubscription); err != nil {
			return fmt.Errorf("failed to update subscription channel of 'cephcsi-operator' to %v: %v", c.subscriptionChannel, err)
		}
	}
	return nil
}

func (c *OperatorConfigMapReconciler) reconcileODFSnapshotterSubscription() error {
	odfSnapshotterSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "odf-external-snapshotter-operator")
	if err != nil {
		return err
	}
	if c.subscriptionChannel != "" && c.subscriptionChannel != odfSnapshotterSubscription.Spec.Channel {
		odfSnapshotterSubscription.Spec.Channel = c.subscriptionChannel
		if err := c.update(odfSnapshotterSubscription); err != nil {
			return fmt.Errorf("failed to update subscription channel of 'odf-external-snapshotter-operator' to %v: %v", c.subscriptionChannel, err)
		}
	}
	return nil
}

func (c *OperatorConfigMapReconciler) reconcileWebhookService() error {
	svc := &corev1.Service{}
	svc.Name = templates.WebhookServiceName
	svc.Namespace = c.OperatorNamespace
	err := c.createOrUpdate(svc, func() error {
		if err := c.own(svc); err != nil {
			return err
		}
		utils.AddAnnotation(svc, utils.ServingCertSecretAnnotation, "ocs-client-webhook-cert-secret")
		templates.WebhookService.Spec.DeepCopyInto(&svc.Spec)
		return nil
	})
	if err != nil {
		return err
	}
	c.log.Info("successfully reconcile webhook service")
	return nil
}

func (c *OperatorConfigMapReconciler) list(obj client.ObjectList, opts ...client.ListOption) error {
	return c.List(c.ctx, obj, opts...)
}

func (c *OperatorConfigMapReconciler) update(obj client.Object, opts ...client.UpdateOption) error {
	return c.Update(c.ctx, obj, opts...)
}

func (c *OperatorConfigMapReconciler) delete(obj client.Object, opts ...client.DeleteOption) error {
	if err := c.Delete(c.ctx, obj, opts...); err != nil && !kerrors.IsNotFound(err) {
		return err
	}
	return nil
}

func getSubscriptionByPackageName(
	ctx context.Context,
	kubeClient client.Client,
	namespace string,
	pkgName string,
) (*opv1a1.Subscription, error) {
	subList := &opv1a1.SubscriptionList{}
	if err := kubeClient.List(
		ctx,
		subList,
		client.MatchingFields{subPackageIndexName: pkgName},
		client.InNamespace(namespace),
		client.Limit(1),
	); err != nil {
		return nil, fmt.Errorf("failed to list subscriptions: %v", err)
	}

	if len(subList.Items) == 0 {
		return nil, kerrors.NewNotFound(opv1a1.Resource("subscriptions"), pkgName)
	} else if len(subList.Items) > 1 {
		return nil, fmt.Errorf("more than one subscription found for %v", pkgName)
	}

	return &subList.Items[0], nil
}

func (c *OperatorConfigMapReconciler) getDesiredSubscriptionChannel(storageClients *v1alpha1.StorageClientList) (string, error) {

	var desiredChannel string
	for idx := range storageClients.Items {
		// empty if annotation doesn't exist or else gets desired channel
		channel := storageClients.
			Items[idx].
			GetAnnotations()[utils.DesiredSubscriptionChannelAnnotationKey]
		// skip clients with no/empty desired channel annotation
		if channel != "" {
			// check if we already established a desired channel
			if desiredChannel == "" {
				desiredChannel = channel
			}
			// check for agreement between clients
			if channel != desiredChannel {
				desiredChannel = ""
				// two clients didn't agree for a same channel and no need to continue further
				break
			}
		}
	}

	clientSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "ocs-client-operator")
	if err != nil {
		return "", err
	}

	if desiredChannel != clientSubscription.Spec.Channel {
		// this condition happens when the provider is ahead of the client(s) but client operator upgrade is not
		// triggered, we shouldn't error out here but go ahead and complete the current reconcile
		c.log.Info("Skipping subs update of dependencies: client operator Subscription channel needs an update")
		return "", nil
	}

	return desiredChannel, nil
}

func (c *OperatorConfigMapReconciler) getImageSetConfigMapName(clusterVersion string) (string, error) {
	configMaps := &corev1.ConfigMapList{}
	if err := c.list(configMaps, client.InNamespace(c.OperatorNamespace), client.HasLabels{csiImagesConfigMapLabel}); err != nil {
		return "", err
	}
	platformVersion := version.MustParseGeneric(clusterVersion)
	closestMinor, largestMinor := int64(-1), int64(-1)
	var configMapName string
	for idx := range configMaps.Items {
		cm := &configMaps.Items[idx]
		imageVersion := version.MustParseGeneric(cm.GetLabels()[csiImagesConfigMapLabel])
		c.log.Info("searching for the most compatible CSI image version", "CSI", imageVersion, "Platform", platformVersion)

		// only check image versions that are not higher than platform
		if imageVersion.Major() == platformVersion.Major() && imageVersion.Minor() <= platformVersion.Minor() {
			// filter the images closes to platform version
			if int64(imageVersion.Minor()) > closestMinor {
				configMapName = cm.Name
				closestMinor = int64(imageVersion.Minor())
			}
			// exact match and early exit
			if closestMinor == int64(platformVersion.Minor()) {
				break
			}
		} else if imageVersion.Major() < platformVersion.Major() && closestMinor == -1 {
			// cross major versions and no early exit as closestMinor may still
			// can be found in same major release in the remaining slice
			if int64(imageVersion.Minor()) > largestMinor {
				configMapName = cm.Name
				largestMinor = int64(imageVersion.Minor())
			}
		} else {
			c.log.Info("skipping imagesets with version greater than platform version")
		}
	}

	if configMapName == "" {
		return "", fmt.Errorf("failed to find configmap containing images suitable for %v platform version", platformVersion)
	}
	return configMapName, nil
}

func (c *OperatorConfigMapReconciler) deleteDelegatedCSI() error {
	// NOTE: csi operator config and driver CRs are garbage collected via ownerref, so we need to remove only SCC
	scc := &secv1.SecurityContextConstraints{}
	scc.Name = templates.SCCName
	if err := c.delete(scc); err != nil {
		return err
	}
	return nil
}

func addSubscriptionPackageIndexer(ctx context.Context, mgr ctrl.Manager) error {
	if subPackageIndexerRegistered {
		return nil
	}

	if err := mgr.GetCache().IndexField(ctx, &opv1a1.Subscription{}, subPackageIndexName, func(o client.Object) []string {
		if sub := o.(*opv1a1.Subscription); sub != nil {
			return []string{sub.Spec.Package}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("unable to set up FieldIndexer for subscription package name: %v", err)
	}

	subPackageIndexerRegistered = true
	return nil
}

func (c *OperatorConfigMapReconciler) checkIfTNFCluster() (bool, error) {
	infra := &configv1.Infrastructure{}
	infra.Name = "cluster"
	err := c.Get(c.ctx, client.ObjectKeyFromObject(infra), infra)
	if err != nil {
		return false, err
	}

	if infra.Status.ControlPlaneTopology == "" {
		return false, fmt.Errorf("controlPlaneTopology is not set in infrastructure resource")
	}

	isTnfCluster := infra.Status.ControlPlaneTopology == "DualReplica"
	c.log.Info("Cluster is running in DualReplica topology (TwoNodeFenced)", "DualReplica", isTnfCluster)

	return isTnfCluster, nil
}

func (c *OperatorConfigMapReconciler) hasPersistentVolumesWithDriver(driverName string) (bool, error) {
	pvList := &corev1.PersistentVolumeList{}
	if err := c.list(pvList, client.MatchingFields{pvDriverIndexName: driverName}, client.Limit(1)); err != nil {
		return false, fmt.Errorf("failed to list %s driver PVs: %v", driverName, err)
	}
	return len(pvList.Items) != 0, nil
}

func (c *OperatorConfigMapReconciler) hasVolumeSnapshotContentsWithDriver(driverName string) (bool, error) {
	vscList := &snapapi.VolumeSnapshotContentList{}
	if err := c.list(vscList, client.MatchingFields{vscDriverIndexName: driverName}, client.Limit(1)); err != nil {
		return false, fmt.Errorf("failed to list %s driver VolumeSnapshotContents: %v", driverName, err)
	}
	return len(vscList.Items) != 0, nil
}

func (c *OperatorConfigMapReconciler) reconcileRbdSMSService() error {
	svc := &corev1.Service{}
	svc.Name = templates.SnapshotMetadataServiceName
	svc.Namespace = c.OperatorNamespace
	if err := c.createOrUpdate(svc, func() error {
		if err := c.own(svc); err != nil {
			return err
		}
		utils.AddAnnotation(svc, utils.ServingCertSecretAnnotation, templates.SnapshotMetadataTLSSecretName)
		svc.Spec.Ports = []corev1.ServicePort{{
			Port:       templates.SnapshotMetadataServicePort,
			TargetPort: intstr.FromInt32(templates.SnapshotMetadataGRPCPort),
		}}
		svc.Spec.Selector = map[string]string{"app": templates.RBDDriverName + "-ctrlplugin"}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile snapshot metadata service: %w", err)
	}
	return nil
}

func (c *OperatorConfigMapReconciler) reconcileRbdSMSSpecConfigMap() error {
	// openshift-service-ca.crt is auto-created per namespace by OpenShift service-CA operator
	caCM := &corev1.ConfigMap{}
	caCM.Name = utils.OpenShiftServiceCAConfigMapName
	caCM.Namespace = c.OperatorNamespace
	if err := c.get(caCM); err != nil {
		return fmt.Errorf("failed to get ConfigMap %s/%s: %w", c.OperatorNamespace, utils.OpenShiftServiceCAConfigMapName, err)
	}
	caCert := caCM.Data[utils.ServiceCACertKey]
	if caCert == "" {
		c.log.Info("service CA cert not yet available, waiting for requeue", "configMap", utils.OpenShiftServiceCAConfigMapName)
		return nil
	}

	cm := &corev1.ConfigMap{}
	cm.Name = templates.SnapshotMetadataConfigName
	cm.Namespace = c.OperatorNamespace
	if err := c.createOrUpdate(cm, func() error {
		if err := c.own(cm); err != nil {
			return err
		}
		cm.Data = map[string]string{
			"address": fmt.Sprintf("%s.%s.svc:%d",
				templates.SnapshotMetadataServiceName,
				c.OperatorNamespace,
				templates.SnapshotMetadataServicePort),
			"audience":   templates.RBDDriverName,
			"caCert":     caCert,
			"driverName": templates.RBDDriverName,
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile snapshot metadata spec ConfigMap: %w", err)
	}
	return nil
}

func (c *OperatorConfigMapReconciler) reconcileOperatorServiceMonitor() error {
	// openshift-service-ca.crt is auto-created per namespace by OpenShift service-CA operator
	caCM := &corev1.ConfigMap{}
	caCM.Name = utils.OpenShiftServiceCAConfigMapName
	caCM.Namespace = c.OperatorNamespace
	if err := c.get(caCM); err != nil {
		return fmt.Errorf("failed to get ConfigMap %s: %w", client.ObjectKeyFromObject(caCM), err)
	}
	if caCM.Data[utils.ServiceCACertKey] == "" {
		c.log.Info("service CA cert not yet available, waiting for requeue", "configMap", caCM.Name)
		return nil
	}

	sm := &monitoringv1.ServiceMonitor{}
	sm.Name = templates.OperatorServiceMonitorName
	sm.Namespace = c.OperatorNamespace
	if err := c.createOrUpdate(sm, func() error {
		if err := c.own(sm); err != nil {
			return err
		}
		templates.OperatorServiceMonitor.Spec.DeepCopyInto(&sm.Spec)
		sm.Spec.Endpoints[0].TLSConfig = &monitoringv1.TLSConfig{
			SafeTLSConfig: monitoringv1.SafeTLSConfig{
				ServerName: ptr.To(fmt.Sprintf("%s.%s.svc", templates.MetricsServiceName, c.OperatorNamespace)),
				CA: monitoringv1.SecretOrConfigMap{
					ConfigMap: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: utils.OpenShiftServiceCAConfigMapName},
						Key:                  utils.ServiceCACertKey,
					},
				},
			},
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile operator ServiceMonitor: %w", err)
	}
	return nil
}

func (c *OperatorConfigMapReconciler) shouldDisableAutoFencing() bool {
	infra := &configv1.Infrastructure{}
	infra.Name = "cluster"
	if err := c.get(infra); err != nil {
		c.log.Info("failed to fetch infrastructure resource", "error", err)
		return true
	}
	if infra.Status.PlatformStatus != nil && infra.Status.PlatformStatus.Type == configv1.KubevirtPlatformType {
		return true
	}
	return false
}

func (c *OperatorConfigMapReconciler) manageRecipeSubscriptionOwnership() error {
	drClusterConfigList := &ramenv1alpha1.DRClusterConfigList{}
	if err := c.list(drClusterConfigList, client.Limit(1)); err != nil {
		if meta.IsNoMatchError(err) {
			return c.deleteRecipeSubsAndCsv()
		}
		return fmt.Errorf("failed to list DRClusterConfigs: %w", err)
	} else if len(drClusterConfigList.Items) == 0 {
		return c.deleteRecipeSubsAndCsv()
	}

	recipeOperatorSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "recipe")
	if client.IgnoreNotFound(err) != nil {
		return err
	} else if recipeOperatorSubscription == nil {
		return nil
	} else if utils.AddLabel(recipeOperatorSubscription, "odf.openshift.io/ownership-released", "true") {
		if err := c.update(recipeOperatorSubscription); err != nil {
			return err
		}
	}

	return nil
}

func (c *OperatorConfigMapReconciler) deleteRecipeSubsAndCsv() error {
	recipeOperatorSubscription, err := getSubscriptionByPackageName(c.ctx, c.Client, c.OperatorNamespace, "recipe")
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	if recipeOperatorSubscription != nil {
		if recipeOperatorSubscription.GetDeletionTimestamp().IsZero() {
			if err := c.delete(recipeOperatorSubscription); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
		return fmt.Errorf("waiting for recipe subs to be deleted before deleting the csv")
	}

	csvList := &metav1.PartialObjectMetadataList{}
	csvList.SetGroupVersionKind(opv1a1.SchemeGroupVersion.WithKind("ClusterServiceVersion"))
	if err := c.list(csvList, client.InNamespace(c.OperatorNamespace)); err != nil {
		return fmt.Errorf("failed to list csv: %v", err)
	}
	recipeCsvList := utils.Filter(csvList.Items, func(csv *metav1.PartialObjectMetadata) bool {
		return strings.HasPrefix(csv.Name, "recipe")
	})
	for i := range recipeCsvList {
		csv := &recipeCsvList[i]
		if csv.GetDeletionTimestamp().IsZero() {
			if err := c.delete(csv); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed to delete recipe operator csv: %v", err)
			}
		}
	}
	return nil
}

func adjustPluginCpuResourcesForIbmZ(resources any, adjustFactor float64) {
	if resources == nil {
		return
	}
	for _, req := range resourceRequirementsFromStruct(resources) {
		adjustCpuResourcesForIbmZ(req, adjustFactor)
	}
}

func resourceRequirementsFromStruct(spec any) []*corev1.ResourceRequirements {
	v := reflect.ValueOf(spec).Elem()
	reqs := make([]*corev1.ResourceRequirements, 0, v.NumField())
	for i := 0; i < v.NumField(); i++ {
		req, ok := v.Field(i).Interface().(*corev1.ResourceRequirements)
		if ok && req != nil {
			reqs = append(reqs, req)
		}
	}
	return reqs
}

func adjustCpuResourcesForIbmZ(req *corev1.ResourceRequirements, adjustFactor float64) {
	if req == nil {
		return
	}
	if cpuQty, exists := req.Requests[corev1.ResourceCPU]; exists {
		req.Requests[corev1.ResourceCPU] = utils.AdjustCPU(cpuQty, adjustFactor)
	}
}

func buildContainerExtraArgs(tlsProfile *ocstlsv1.TLSProfile) (map[string][]string, error) {
	tlsContainers := []struct {
		name   string
		domain string
	}{
		{"csi-addons", "csiaddons.openshift.io"},
		{"csi-snapshot-metadata", "cbt.storage.k8s.io"},
	}

	extraArgs := map[string][]string{}

	for _, ct := range tlsContainers {
		args, err := containerTLSArgs(tlsProfile, ct.domain)
		if err != nil {
			return nil, fmt.Errorf("invalid TLSProfile config for %s: %w", ct.name, err)
		}
		if len(args) > 0 {
			extraArgs[ct.name] = append(extraArgs[ct.name], args...)
		}
	}

	if len(extraArgs) == 0 {
		return nil, nil
	}
	return extraArgs, nil
}

func containerTLSArgs(tlsProfile *ocstlsv1.TLSProfile, domain string) ([]string, error) {
	goTLS, err := utils.BuildServerTLSOpts(tlsProfile, domain, "")
	if err != nil {
		return nil, err
	}
	if goTLS == nil {
		return nil, nil
	}

	var args []string

	switch goTLS.MinVersion {
	case tls.VersionTLS12:
		args = append(args, "--tls-min-version=VersionTLS12")
	case tls.VersionTLS13:
		args = append(args, "--tls-min-version=VersionTLS13")
	}

	if len(goTLS.CipherSuites) > 0 {
		ciphers := make([]string, len(goTLS.CipherSuites))
		for i, id := range goTLS.CipherSuites {
			ciphers[i] = tls.CipherSuiteName(id)
		}
		args = append(args, fmt.Sprintf("--tls-cipher-suites=%s", strings.Join(ciphers, ",")))
	}

	if len(goTLS.CurvePreferences) > 0 {
		curves := make([]string, len(goTLS.CurvePreferences))
		for i, id := range goTLS.CurvePreferences {
			curves[i] = id.String()
		}
		args = append(args, fmt.Sprintf("--tls-curve-preferences=%s", strings.Join(curves, ",")))
	}

	return args, nil
}
