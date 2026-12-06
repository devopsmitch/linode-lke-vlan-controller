// Package k8s adapts the Kubernetes API to what the controller needs.
package k8s

import (
	"errors"
	"fmt"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const fieldManager = "linode-lke-vlan-controller"

// requestTimeout bounds every API call so a hung API server cannot stall the loop.
const requestTimeout = 30 * time.Second

// Options identify this controller instance.
type Options struct {
	// Holder is written to the cordoned-by annotation when this controller cordons a node.
	Holder string
	// PodNamespace and PodName identify the controller's own pod, which is never evicted.
	PodNamespace string
	PodName      string
}

type Client struct {
	cs   kubernetes.Interface
	opts Options
}

func New(cs kubernetes.Interface, opts Options) *Client { return &Client{cs: cs, opts: opts} }

// Connect builds a clientset from the in-cluster config, falling back to the
// default kubeconfig (KUBECONFIG or ~/.kube/config) for local runs.
func Connect() (kubernetes.Interface, error) {
	cfg, err := restConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	return cs, nil
}

func restConfig() (*rest.Config, error) {
	cfg, err := rest.InClusterConfig()
	if errors.Is(err, rest.ErrNotInCluster) {
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("load kubernetes config: %w", err)
	}
	cfg.Timeout = requestTimeout
	cfg.UserAgent = fieldManager
	return cfg, nil
}
