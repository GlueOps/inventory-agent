package collect

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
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

// versionPattern is what a version string may look like: no whitespace,
// quotes or markup. "/" is allowed because GlueKube images built from a branch
// carry the branch name (feat/foo) as gluekube_version.
var versionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+/-]*$`)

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
		GluekubeVersion:          cleanVersion(cm.Data["gluekube_version"]),
		ControlPlaneNodeVersions: versionList(cm.Data, "control_plane_node_versions", log),
		WorkerNodeVersions:       versionList(cm.Data, "worker_node_versions", log),
	}
	if gk.GluekubeVersion == "" && gk.ControlPlaneNodeVersions == nil && gk.WorkerNodeVersions == nil {
		return nil
	}
	return gk
}

// cleanVersion trims v and returns it, or "" if it is blank, longer than
// maxVersionLen or not shaped like a version.
func cleanVersion(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > maxVersionLen || !versionPattern.MatchString(v) {
		return ""
	}
	return v
}

// versionList decodes a ConfigMap value holding a JSON array of strings, such
// as '["v1.34.12","v1.35.9"]'. Entries are cleaned with cleanVersion and
// invalid ones dropped, in the order given, keeping at most maxVersionEntries.
// A missing key, malformed JSON, a non-string entry or no valid entry yields
// nil (the field is omitted); only the key name is logged.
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
	for _, v := range in {
		if v = cleanVersion(v); v != "" && len(out) < maxVersionEntries {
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
