// Package sandbox owns the throwaway cluster that experiments run in.
//
// It is the only package that writes to a cluster, and it only writes to one it made: the API
// server has to be on this machine, and has to carry the marker that Open put there. The
// user's own kubeconfig is never read.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/cluster/nodes"
	"sigs.k8s.io/kind/pkg/exec"
)

const (
	// DefaultName is the name of the kind cluster.
	DefaultName = "kubisect"
	// marker is a ConfigMap in kube-system that says the cluster may be written to.
	marker    = "kubisect-sandbox"
	podSubnet = "10.244.0.0/16"
)

// Starting is how the messages about the steps of starting a cluster begin. They matter only
// until the next one comes.
const Starting = "test cluster: "

// Options say what kind of cluster is needed.
type Options struct {
	// Name of the kind cluster, DefaultName when empty.
	Name string
	// NodeImage picks the Kubernetes version, for example kindest/node:v1.36.1. Empty means
	// the default of the kind release that kubisect is built with.
	NodeImage string
	// Keep leaves the cluster running on Close, so that the next run starts at once.
	Keep bool
	// AllowEgress lets pods reach the network outside of the cluster.
	AllowEgress bool
	// Log receives progress messages. It may be nil.
	Log func(string)
}

// Sandbox is a running throwaway cluster.
type Sandbox struct {
	name       string
	tool       string // docker, podman or nerdctl
	kubeconfig string
	stamp      string // exists while a cluster made by kubisect does
	keep       bool
	log        func(string)
	unlock     func()

	provider *cluster.Provider
	node     nodes.Node

	client    kubernetes.Interface
	dynamic   dynamic.Interface
	discovery discovery.CachedDiscoveryInterface
	mapper    *restmapper.DeferredDiscoveryRESTMapper
	warnings  *warnings

	// What the current app put into the cluster, for Reset.
	created    []reference
	namespaces map[string]bool
	labelled   map[string]bool
}

// Open starts the sandbox, or reuses one that an earlier run kept.
func Open(ctx context.Context, opts Options) (*Sandbox, error) {
	if opts.Name == "" {
		opts.Name = DefaultName
	}
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	dir, err := cacheDir()
	if err != nil {
		return nil, err
	}
	unlock, err := lock(filepath.Join(dir, opts.Name+".lock"))
	if err != nil {
		return nil, fmt.Errorf("another kubisect run is using the sandbox %q: wait for it, or pick another name with --sandbox", opts.Name)
	}
	tool := containerTool()
	s := &Sandbox{
		name:       opts.Name,
		tool:       tool,
		kubeconfig: filepath.Join(dir, opts.Name+".kubeconfig"),
		stamp:      filepath.Join(dir, opts.Name+".created"),
		keep:       opts.Keep,
		log:        opts.Log,
		unlock:     unlock,
		provider:   newProvider(tool, opts.Log),
		warnings:   &warnings{},
		namespaces: map[string]bool{},
		labelled:   map[string]bool{},
	}
	fresh, err := s.start(ctx, opts)
	if err != nil {
		if fresh {
			_ = s.destroy()
		}
		unlock()
		return nil, err
	}
	return s, nil
}

func (s *Sandbox) start(ctx context.Context, opts Options) (fresh bool, err error) {
	running, err := s.provider.List()
	if err != nil {
		return false, s.unreachable(err)
	}
	if fresh = !slices.Contains(running, s.name); fresh {
		if err := s.create(ctx, opts.NodeImage, running); err != nil {
			return true, err
		}
	} else {
		s.log("reusing the test cluster")
		if err := s.provider.ExportKubeConfig(s.name, s.kubeconfig, false); err != nil {
			return false, fmt.Errorf("sandbox %q does not answer, remove it with \"kubisect clean\": %w", s.name, err)
		}
	}
	if err := s.connect(); err != nil {
		return fresh, err
	}
	if fresh {
		err = s.setMarker(ctx)
	} else {
		err = s.checkMarker(ctx)
	}
	if err != nil {
		return fresh, err
	}
	if err := setEgress(opts.AllowEgress, func(program string, args ...string) error {
		return s.node.CommandContext(ctx, program, args...).Run()
	}); err != nil {
		return fresh, err
	}
	if err := s.setDNS(ctx, opts.AllowEgress); err != nil {
		return fresh, err
	}
	if err := s.waitForSystem(ctx); err != nil {
		return fresh, err
	}
	if !fresh {
		return fresh, s.clear(ctx)
	}
	return fresh, nil
}

// unreachable says why the container tool does not work.
func (s *Sandbox) unreachable(err error) error {
	return fmt.Errorf("cannot use %s: %w", s.tool, inItsWords(err))
}

// inItsWords returns what a command wrote when it failed. That says more than its exit code.
func inItsWords(err error) error {
	if command := exec.RunErrorForError(err); command != nil {
		if output := strings.TrimSpace(string(command.Output)); output != "" {
			return errors.New(output)
		}
	}
	return err
}

// create makes the kind cluster. kind cannot be interrupted, so on cancel the half-made
// cluster is deleted under its feet. others are the kind clusters that run already.
func (s *Sandbox) create(ctx context.Context, image string, others []string) error {
	s.warnAboutMemory()
	s.log("creating a throwaway kind cluster")
	options := []cluster.CreateOption{
		cluster.CreateWithKubeconfigPath(s.kubeconfig),
		cluster.CreateWithRetain(true), // to find out why, when it does not start
		cluster.CreateWithWaitForReady(3 * time.Minute),
		cluster.CreateWithDisplayUsage(false),
		cluster.CreateWithDisplaySalutation(false),
		cluster.CreateWithV1Alpha4Config(&v1alpha4.Cluster{
			Networking: v1alpha4.Networking{APIServerAddress: "127.0.0.1", PodSubnet: podSubnet},
		}),
	}
	if image != "" {
		options = append(options, cluster.CreateWithNodeImage(image))
	}
	if err := os.WriteFile(s.stamp, nil, 0o600); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- s.provider.Create(s.name, options...) }()
	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		if reason := whyNotStarted(s.journal(ctx)+err.Error(), others); reason != "" {
			err = errors.New(reason)
		}
		return fmt.Errorf("could not create the kind cluster: %w", err)
	case <-ctx.Done():
		_ = s.provider.Delete(s.name, s.kubeconfig)
		<-done
		return ctx.Err()
	}
}

// journal returns the last messages from inside of the node, if there is one.
func (s *Sandbox) journal(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var text strings.Builder
	all, _ := s.provider.ListInternalNodes(s.name)
	for _, node := range all {
		_ = node.CommandContext(ctx, "journalctl", "--no-pager", "-n", "500").SetStdout(&text).Run()
	}
	return text.String()
}

func (s *Sandbox) connect() error {
	config, err := clientcmd.BuildConfigFromFlags("", s.kubeconfig)
	if err != nil {
		return err
	}
	if err := guardHost(config.Host); err != nil {
		return err
	}
	config.QPS = -1 // it is our own cluster, there is nobody to be polite to
	config.WarningHandler = s.warnings
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	if s.dynamic, err = dynamic.NewForConfig(config); err != nil {
		return err
	}
	s.client = client
	s.discovery = memory.NewMemCacheClient(client.Discovery())
	s.mapper = restmapper.NewDeferredDiscoveryRESTMapper(s.discovery)

	all, err := s.provider.ListInternalNodes(s.name)
	if err != nil {
		return err
	}
	if len(all) != 1 {
		return fmt.Errorf("sandbox %q has %d nodes, expected 1", s.name, len(all))
	}
	s.node = all[0]
	return nil
}

// guardHost refuses every API server that is not on this machine.
func guardHost(host string) error {
	parsed, err := url.Parse(host)
	if err == nil {
		name := parsed.Hostname()
		if ip := net.ParseIP(name); name == "localhost" || ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("refusing to use the API server %q: kubisect only works in its own cluster on this machine", host)
}

func (s *Sandbox) setMarker(ctx context.Context) error {
	return retry(ctx, func() error {
		_, err := s.client.CoreV1().ConfigMaps("kube-system").Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: marker},
			Data:       map[string]string{"about": "Throwaway cluster made by kubisect. Everything in it can be deleted at any time."},
		}, metav1.CreateOptions{})
		return err
	})
}

// checkMarker makes sure that this is a cluster kubisect created. It runs before every write.
func (s *Sandbox) checkMarker(ctx context.Context) error {
	var err error
	if retryErr := retry(ctx, func() error {
		_, err = s.client.CoreV1().ConfigMaps("kube-system").Get(ctx, marker, metav1.GetOptions{})
		return err
	}); retryErr == nil {
		return nil
	}
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("kubisect did not create the kind cluster %q, so it will not touch it: pick another name with --sandbox", s.name)
	}
	return fmt.Errorf("the sandbox does not answer: %w", err)
}

// waitForSystem waits for DNS and storage. An app that starts before them may crash for a
// reason that has nothing to do with its config.
func (s *Sandbox) waitForSystem(ctx context.Context) error {
	s.log(Starting + "waiting for its DNS")
	deadline := time.Now().Add(3 * time.Minute)
	for {
		ready := true
		for _, namespace := range []string{"kube-system", "local-path-storage"} {
			deployments, err := s.client.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
			if err != nil || namespace == "kube-system" && len(deployments.Items) == 0 {
				ready = false
				continue
			}
			for _, d := range deployments.Items {
				ready = ready && rolledOut(d)
			}
		}
		if ready {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("the test cluster did not become ready in 3 minutes")
		}
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
	}
}

// Close deletes the cluster, or empties it when it should be kept.
func (s *Sandbox) Close() error {
	defer s.unlock()
	if s.keep {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return s.Reset(ctx)
	}
	s.log("removing the test cluster")
	return s.destroy()
}

func (s *Sandbox) destroy() error {
	return errors.Join(s.provider.Delete(s.name, s.kubeconfig), removeIfThere(s.kubeconfig), removeIfThere(s.stamp))
}

// Kubeconfig is the path to the credentials of the sandbox.
func (s *Sandbox) Kubeconfig() string { return s.kubeconfig }

// Delete removes a sandbox that was kept or left behind. It reports whether there was one.
func Delete(name string) (bool, error) {
	if name == "" {
		name = DefaultName
	}
	dir, err := cacheDir()
	if err != nil {
		return false, err
	}
	unlock, err := lock(filepath.Join(dir, name+".lock"))
	if err != nil {
		return false, fmt.Errorf("another kubisect run is using the sandbox %q", name)
	}
	defer unlock()
	tool := containerTool()
	s := &Sandbox{
		name:       name,
		tool:       tool,
		kubeconfig: filepath.Join(dir, name+".kubeconfig"),
		stamp:      filepath.Join(dir, name+".created"),
		provider:   newProvider(tool, nil),
		warnings:   &warnings{},
	}
	running, err := s.provider.List()
	if err != nil {
		return false, s.unreachable(err)
	}
	if !slices.Contains(running, name) {
		return false, errors.Join(removeIfThere(s.kubeconfig), removeIfThere(s.stamp))
	}
	// The stamp is enough: a cluster that broke halfway does not answer any more, and still
	// has to be removable.
	if _, err := os.Stat(s.stamp); err != nil {
		return false, fmt.Errorf("kubisect did not create the kind cluster %q, so it will not touch it", name)
	}
	return true, s.destroy()
}

func cacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "kubisect")
	return dir, os.MkdirAll(dir, 0o700)
}

func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func isSystem(namespace string) bool {
	return slices.Contains([]string{"kube-system", "kube-public", "kube-node-lease", "local-path-storage"}, namespace)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// retry repeats a call while the API server is only busy or restarting.
func retry(ctx context.Context, call func() error) error {
	for try := 0; ; try++ {
		err := call()
		if err == nil || !isTemporary(err) || try >= 20 {
			return err
		}
		if sleepErr := sleep(ctx, 250*time.Millisecond); sleepErr != nil {
			return sleepErr
		}
	}
}

func isTemporary(err error) bool {
	if apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsTimeout(err) {
		return true
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return strings.Contains(err.Error(), "etcdserver")
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}
