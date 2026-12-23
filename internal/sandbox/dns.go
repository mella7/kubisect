package sandbox

import (
	"context"
	"encoding/json"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// insideOnly is a Corefile that knows the names in the cluster, and says that all others do
// not exist. The usual one asks the name server of this machine for them, which cannot be
// reached from the sandbox. Some resolvers take a name server without an answer as a reason to
// give up on names that do exist.
const insideOnly = `cluster.local:53 in-addr.arpa:53 ip6.arpa:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       ttl 30
    }
    loadbalance
}
.:53 {
    errors
    template ANY ANY {
       rcode NXDOMAIN
    }
}
`

// setDNS decides whether pods can look up names outside of the cluster.
func (s *Sandbox) setDNS(ctx context.Context, outside bool) error {
	const annotation, original = "kubisect/dns", "Corefile.original"
	mode := map[bool]string{true: "all names", false: "names in the cluster"}[outside]

	return retry(ctx, func() error {
		dns, err := s.client.AppsV1().Deployments("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
		if err != nil {
			return err
		}
		now, changed := dns.Spec.Template.Annotations[annotation]
		if now == mode || !changed && outside {
			return nil
		}
		config, err := s.client.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
		if err != nil {
			return err
		}
		usual, saved := config.Data[original]
		if !saved {
			usual = config.Data["Corefile"]
		}
		wanted := usual
		if !outside {
			wanted = insideOnly
		}
		patch := func(body any) []byte {
			text, _ := json.Marshal(body) // plain maps always encode
			return text
		}
		if _, err := s.client.CoreV1().ConfigMaps("kube-system").Patch(ctx, "coredns", types.MergePatchType, patch(map[string]any{
			"data": map[string]any{"Corefile": wanted, original: usual},
		}), metav1.PatchOptions{}); err != nil {
			return err
		}
		// The new annotation is what restarts it. One replica is enough here.
		_, err = s.client.AppsV1().Deployments("kube-system").Patch(ctx, "coredns", types.MergePatchType, patch(map[string]any{
			"spec": map[string]any{"replicas": 1, "template": map[string]any{
				"metadata": map[string]any{"annotations": map[string]any{annotation: mode}},
			}},
		}), metav1.PatchOptions{})
		return err
	})
}

// rolledOut tells whether all pods of a deployment are there, and are the latest ones.
func rolledOut(d appsv1.Deployment) bool {
	wanted := int32(1)
	if d.Spec.Replicas != nil {
		wanted = *d.Spec.Replicas
	}
	return d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas >= wanted &&
		d.Status.AvailableReplicas >= wanted && d.Status.Replicas == d.Status.UpdatedReplicas
}
