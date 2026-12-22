/*
Copyright 2026 Red Hat, Inc.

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

package alert

import (
	"context"
	"strings"

	csiopv1 "github.com/ceph/ceph-csi-operator/api/v1"
	snapapi "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	opv1a1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/red-hat-storage/ocs-client-operator/api/v1alpha1"
	"github.com/red-hat-storage/ocs-client-operator/pkg/templates"
	"github.com/red-hat-storage/ocs-client-operator/pkg/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	ocsClientOperatorPackageName = "ocs-client-operator"
)

var _ prometheus.Collector = &ResourceCollector{}

// ResourceCollector exposes resource counts and upgrade status as Prometheus metrics.
// It reads from the controller-runtime cache (cached client) during each
// Prometheus scrape, so no background polling loop is needed.
type ResourceCollector struct {
	client            client.Client
	operatorNamespace string
}

// NewResourceCollector creates a collector that counts CephFS PVs,
// ODF VolumeGroupSnapshotContent resources, and checks upgrade status.
func NewResourceCollector(c client.Client, operatorNamespace string) *ResourceCollector {
	return &ResourceCollector{client: c, operatorNamespace: operatorNamespace}
}

// Describe implements prometheus.Collector.
// Empty on purpose -- unchecked collector.
func (c *ResourceCollector) Describe(chan<- *prometheus.Desc) {}

// Collect implements prometheus.Collector.
func (c *ResourceCollector) Collect(ch chan<- prometheus.Metric) {
	ctx := context.Background()

	storageClients := &v1alpha1.StorageClientList{}
	if err := c.client.List(ctx, storageClients); err != nil {
		klog.Errorf("failed to list StorageClients: %v", err)
		return
	}

	c.collectPVCount(ctx, ch, storageClients, templates.CephFsDriverName)
	c.collectVSCCount(ctx, ch, storageClients, templates.CephFsDriverName)
	c.collectUpgradeRequired(ctx, ch, storageClients)
	c.collectCertStatus(ch, storageClients)
}

// boolToFloat64 maps true to 1 and false to 0 for gauge metric values.
func boolToFloat64(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// collectCertStatus reports whether each StorageClient's server CA ConfigMap
// and client cert Secret references are set in the spec (1 = not configured).
func (c *ResourceCollector) collectCertStatus(ch chan<- prometheus.Metric, storageClients *v1alpha1.StorageClientList) {
	desc := prometheus.NewDesc(
		"ocs_client_operator_storage_client_cert_status",
		"mTLS certificate configuration status of the StorageClient (0=configured, 1=not configured in spec)",
		[]string{"storage_client", "cert_type"}, nil,
	)

	for i := range storageClients.Items {
		sc := &storageClients.Items[i]

		if m, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, boolToFloat64(sc.Spec.ServerCAConfigMap.Name == ""), sc.Name, "server_ca"); err == nil {
			ch <- m
		}
		if m, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, boolToFloat64(sc.Spec.ClientCertSecret.Name == ""), sc.Name, "client_cert"); err == nil {
			ch <- m
		}
	}
}

// cephfsClientProfileName returns the name of the ClientProfile owned by sc that is
// configured for CephFS, or the empty string when there is none.
func (c *ResourceCollector) cephfsClientProfileName(ctx context.Context, sc *v1alpha1.StorageClient) (string, error) {
	profileList := &csiopv1.ClientProfileList{}
	if err := c.client.List(ctx, profileList, client.MatchingFields{utils.OwnerUIDIndexName: string(sc.UID)}); err != nil {
		return "", err
	}
	for i := range profileList.Items {
		if profileList.Items[i].Spec.CephFs != nil {
			return profileList.Items[i].Name, nil
		}
	}
	return "", nil
}

func (c *ResourceCollector) collectPVCount(ctx context.Context, ch chan<- prometheus.Metric, storageClients *v1alpha1.StorageClientList, driverName string) {
	parts := strings.Split(driverName, ".")
	// parts = ["openshift-storage", "cephfs", "csi", "ceph", "com"]
	driverToken := parts[1]

	desc := prometheus.NewDesc(
		"ocs_client_operator_"+driverToken+"_pv_count",
		"Number of "+driverToken+" PersistentVolumes on this client cluster",
		[]string{"storage_client"}, nil,
	)

	for i := range storageClients.Items {
		sc := &storageClients.Items[i]
		profileName, err := c.cephfsClientProfileName(ctx, sc)
		if err != nil {
			klog.Errorf("failed to get CephFS ClientProfile for StorageClient %q: %v", sc.Name, err)
			continue
		}

		count := 0
		if profileName != "" {
			pvList := &corev1.PersistentVolumeList{}
			if err := c.client.List(ctx, pvList, client.MatchingFields{utils.PVClusterIDIndexName: profileName}); err != nil {
				klog.Errorf("failed to list PersistentVolumes for CephFS ClientProfile %q of StorageClient %q: %v", profileName, sc.Name, err)
				continue
			}
			for j := range pvList.Items {
				if pvList.Items[j].Spec.CSI != nil && pvList.Items[j].Spec.CSI.Driver == driverName {
					count++
				}
			}
		}

		m, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, float64(count), sc.Name)
		if err != nil {
			continue
		}
		ch <- m
	}
}

func (c *ResourceCollector) collectVSCCount(ctx context.Context, ch chan<- prometheus.Metric, storageClients *v1alpha1.StorageClientList, driverName string) {
	desc := prometheus.NewDesc(
		"ocs_client_operator_cephfs_volume_snapshot_content_count",
		"Number of CephFS VolumeSnapshotContent resources on this client cluster",
		[]string{"storage_client"}, nil,
	)

	for i := range storageClients.Items {
		sc := &storageClients.Items[i]
		profileName, err := c.cephfsClientProfileName(ctx, sc)
		if err != nil {
			klog.Errorf("failed to get CephFS ClientProfile for StorageClient %q: %v", sc.Name, err)
			continue
		}

		count := 0
		if profileName != "" {
			vscList := &snapapi.VolumeSnapshotContentList{}
			if err := c.client.List(ctx, vscList, client.MatchingFields{utils.VSCClusterIDIndexName: profileName}); err != nil {
				klog.Errorf("failed to list VolumeSnapshotContents for CephFS ClientProfile %q of StorageClient %q: %v", profileName, sc.Name, err)
				continue
			}
			for j := range vscList.Items {
				if vscList.Items[j].Spec.Driver == driverName {
					count++
				}
			}
		}

		m, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, float64(count), sc.Name)
		if err != nil {
			continue
		}
		ch <- m
	}
}

func (c *ResourceCollector) collectUpgradeRequired(ctx context.Context, ch chan<- prometheus.Metric, storageClients *v1alpha1.StorageClientList) {
	// Get current ocs-client-operator subscription channel
	currentChannel, err := c.getCurrentSubscriptionChannel(ctx)
	if err != nil {
		klog.Errorf("failed to get current ocs-client-operator subscription channel: %v", err)
		return
	}
	if currentChannel == "" {
		return
	}

	desc := prometheus.NewDesc(
		"ocs_client_operator_upgrade_required",
		"Indicates if client operator upgrade is required to match provider (1 = upgrade required)",
		[]string{"storage_client", "desired_channel", "current_channel"}, nil,
	)

	for i := range storageClients.Items {
		sc := &storageClients.Items[i]

		// Get desired channel from annotation
		desiredChannel := sc.GetAnnotations()[utils.DesiredSubscriptionChannelAnnotationKey]
		if desiredChannel == "" {
			// No desired channel annotation, skip this client
			continue
		}

		// Check if upgrade is required
		if desiredChannel != currentChannel {
			m, err := prometheus.NewConstMetric(
				desc,
				prometheus.GaugeValue,
				1, // upgrade required
				sc.Name,
				desiredChannel,
				currentChannel,
			)
			if err != nil {
				continue
			}
			ch <- m
		}
	}
}

// getCurrentSubscriptionChannel returns the current channel of the ocs-client-operator subscription.
func (c *ResourceCollector) getCurrentSubscriptionChannel(ctx context.Context) (string, error) {
	subscriptions := &opv1a1.SubscriptionList{}
	if err := c.client.List(ctx, subscriptions, client.InNamespace(c.operatorNamespace)); err != nil {
		return "", err
	}

	for i := range subscriptions.Items {
		sub := &subscriptions.Items[i]
		if sub.Spec.Package == ocsClientOperatorPackageName {
			return sub.Spec.Channel, nil
		}
	}

	return "", nil
}
