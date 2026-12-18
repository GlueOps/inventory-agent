package collect

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/glueops/inventory-agent/internal/schema"
)

// Cluster collects GET /version and node.status.nodeInfo for every node the
// API lists. Nothing else from the Node object is read.
func Cluster(ctx context.Context, client kubernetes.Interface, log *slog.Logger) schema.ClusterSection {
	section := schema.ClusterSection{SchemaVersion: schema.ClusterSchemaVersion}
	data, err := collectCluster(ctx, client, log)
	if err != nil {
		section.Status = schema.StatusError
		section.Error = Classify(err)
		log.Warn("section failed", "section", "cluster", "reason", section.Error, "error", err.Error())
		return section
	}
	section.Status = schema.StatusOK
	section.Data = data
	return section
}

func collectCluster(ctx context.Context, client kubernetes.Interface, log *slog.Logger) (*schema.ClusterData, error) {
	if client == nil {
		return nil, errNoClient
	}
	ver, err := client.Discovery().ServerVersion()
	if err != nil {
		return nil, err
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	data := &schema.ClusterData{
		K8sVersion: ver.GitVersion,
		K8sMajor:   ver.Major,
		K8sMinor:   ver.Minor,
		Platform:   ver.Platform,
		Nodes:      make([]schema.Node, 0, len(nodes.Items)),
	}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		info := n.Status.NodeInfo
		data.Nodes = append(data.Nodes, schema.Node{
			NodeName:                n.Name,
			KubeletVersion:          info.KubeletVersion,
			OSImage:                 info.OSImage,
			OperatingSystem:         info.OperatingSystem,
			Architecture:            info.Architecture,
			KernelVersion:           info.KernelVersion,
			ContainerRuntimeVersion: info.ContainerRuntimeVersion,
		})
	}
	sort.Slice(data.Nodes, func(i, j int) bool { return data.Nodes[i].NodeName < data.Nodes[j].NodeName })
	data.Gluekube = gluekubeMetadata(ctx, client, log)
	return data, nil
}

// Location and keys of the ConfigMap GlueKube maintains.
const (
	gluekubeNamespace = "default"
	gluekubeConfigMap = "gluekube-metadata"
)

// gluekubeMetadata reads the GlueKube ConfigMap. It is best effort: a missing
// ConfigMap (not a GlueKube cluster, or not yet written), a refused read (the
// ServiceAccount predates the RBAC grant) or any other failure yields nil and
// never fails the cluster section. Only the three known keys are read.
func gluekubeMetadata(ctx context.Context, client kubernetes.Interface, log *slog.Logger) *schema.Gluekube {
	cm, err := client.CoreV1().ConfigMaps(gluekubeNamespace).Get(ctx, gluekubeConfigMap, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			log.Warn("gluekube metadata unavailable", "section", "cluster", "reason", Classify(err), "error", err.Error())
		}
		return nil
	}
	gk := &schema.Gluekube{
		GluekubeVersion:          strings.TrimSpace(cm.Data["gluekube_version"]),
		ControlPlaneNodeVersions: versionList(cm.Data, "control_plane_node_versions", log),
		WorkerNodeVersions:       versionList(cm.Data, "worker_node_versions", log),
	}
	if gk.GluekubeVersion == "" && gk.ControlPlaneNodeVersions == nil && gk.WorkerNodeVersions == nil {
		return nil
	}
	return gk
}

// versionList decodes a ConfigMap value holding a JSON array of strings, such
// as '["v1.34.12","v1.35.9"]'. Entries are trimmed and blank ones dropped, in
// the order given. A missing key, malformed JSON, a non-string entry or an
// empty list yields nil (the field is omitted); only the key name is logged.
func versionList(data map[string]string, key string, log *slog.Logger) []string {
	raw, ok := data[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var in []string
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		log.Warn("gluekube metadata key malformed", "section", "cluster", "key", key, "reason", schema.ErrDecodeFailed)
		return nil
	}
	var out []string
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ClusterUID returns the UID of the kube-system Namespace (a single GET, so
// the RBAC grant can be limited with resourceNames).
func ClusterUID(ctx context.Context, client kubernetes.Interface) (string, error) {
	if client == nil {
		return "", errNoClient
	}
	ns, err := client.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return string(ns.UID), nil
}
