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

	"github.com/glueops/inventory-agent/internal/logging"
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

// Namespace and name of the ConfigMap GlueKube's record-versions playbook writes.
const (
	gluekubeNamespace = "default"
	gluekubeConfigMap = "gluekube-versions"
)

// Bounds on what is copied from the ConfigMap into the payload. Real values
// are short (`v1.35.9`, `v1.35.9-gluekube.5`, `dev`); anyone who can write the
// ConfigMap could otherwise add up to 1 MiB of free text to every snapshot.
const (
	maxVersionLen     = 128
	maxVersionEntries = 32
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
		GluekubeVersion:          singleVersion(cm.Data, "gluekube_version", log),
		ControlPlaneNodeVersions: versionList(cm.Data, "control_plane_node_versions", log),
		WorkerNodeVersions:       versionList(cm.Data, "worker_node_versions", log),
	}
	if gk.GluekubeVersion == "" && gk.ControlPlaneNodeVersions == nil && gk.WorkerNodeVersions == nil {
		return nil
	}
	return gk
}

// warnDropped logs that part of a ConfigMap key was not sent. It names the key
// and the reason, never the value.
func warnDropped(log *slog.Logger, key, reason string) {
	log.Warn("gluekube metadata value dropped", "section", "cluster", "key", key, "reason", reason)
}

// singleVersion returns the trimmed string at key, or "" if it is blank or
// longer than maxVersionLen (the latter is logged).
func singleVersion(data map[string]string, key string, log *slog.Logger) string {
	v := strings.TrimSpace(data[key])
	if len(v) > maxVersionLen {
		warnDropped(log, key, logging.ReasonInvalidValue)
		return ""
	}
	return v
}

// versionList decodes a ConfigMap value holding a JSON array of strings, such
// as '["v1.34.12","v1.35.9"]'. Entries are trimmed and blank ones dropped, in
// the order given. An entry longer than maxVersionLen is dropped, and entries
// past maxVersionEntries are cut; each is logged once per key. A missing key,
// malformed JSON, a non-string entry or no remaining entry yields nil (the
// field is omitted); only the key name is logged, never a value.
func versionList(data map[string]string, key string, log *slog.Logger) []string {
	raw := strings.TrimSpace(data[key])
	if raw == "" {
		return nil
	}
	var in []string
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		log.Warn("gluekube metadata key malformed", "section", "cluster", "key", key, "reason", schema.ErrDecodeFailed)
		return nil
	}
	var out []string
	tooLong, tooMany := false, false
	for _, v := range in {
		v = strings.TrimSpace(v)
		switch {
		case v == "":
		case len(v) > maxVersionLen:
			tooLong = true
		case len(out) >= maxVersionEntries:
			tooMany = true
		default:
			out = append(out, v)
		}
	}
	if tooLong {
		warnDropped(log, key, logging.ReasonInvalidValue)
	}
	if tooMany {
		warnDropped(log, key, logging.ReasonTruncated)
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
