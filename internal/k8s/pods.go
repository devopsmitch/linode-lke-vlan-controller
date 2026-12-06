package k8s

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

const mirrorPodAnnotation = "kubernetes.io/config.mirror"

// EvictResult counts the outcome of one Evict call.
type EvictResult struct {
	Evicted int // eviction accepted
	Blocked int // refused with 429, normally a PodDisruptionBudget. Retried on the next pass
}

// EvictablePods counts the pods still to move off the node. Terminating pods
// count, since they are still running there.
func (c *Client) EvictablePods(ctx context.Context, node string) (int, error) {
	pods, err := c.podsOn(ctx, node)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range pods {
		if c.evictable(&pods[i]) {
			n++
		}
	}
	return n, nil
}

// Evict asks the API to evict every evictable pod on the node, through the
// Eviction API so PodDisruptionBudgets are honoured. One failing pod does not
// stop the others. Each eviction names the pod's UID, so a replacement pod that
// reuses the name (a StatefulSet) is never evicted by mistake.
func (c *Client) Evict(ctx context.Context, node string) (EvictResult, error) {
	pods, err := c.podsOn(ctx, node)
	if err != nil {
		return EvictResult{}, err
	}
	var res EvictResult
	var errs []error
	for i := range pods {
		p := &pods[i]
		if !c.evictable(p) || p.DeletionTimestamp != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		uid := p.UID
		err := c.cs.CoreV1().Pods(p.Namespace).EvictV1(ctx, &policyv1.Eviction{
			ObjectMeta:    metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
			DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}},
		})
		switch {
		case err == nil:
			res.Evicted++
		case apierrors.IsTooManyRequests(err):
			res.Blocked++
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
			// Gone, or replaced by a new pod. The next pass counts what is left.
		default:
			errs = append(errs, fmt.Errorf("evict %s/%s: %w", p.Namespace, p.Name, err))
		}
	}
	return res, errors.Join(errs...)
}

// DeleteFailedPods removes pods in the Failed phase from the node. A reboot
// leaves these records behind. It returns how many it deleted.
func (c *Client) DeleteFailedPods(ctx context.Context, node string) (int, error) {
	pods, err := c.podsOn(ctx, node, fields.OneTermEqualSelector("status.phase", string(corev1.PodFailed)))
	if err != nil {
		return 0, err
	}
	deleted := 0
	var errs []error
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase != corev1.PodFailed {
			continue
		}
		uid := p.UID
		err := c.cs.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		switch {
		case err == nil:
			deleted++
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		default:
			errs = append(errs, fmt.Errorf("delete pod %s/%s: %w", p.Namespace, p.Name, err))
		}
	}
	return deleted, errors.Join(errs...)
}

// podsOn lists pods on the node that are not finished, plus any extra selector.
func (c *Client) podsOn(ctx context.Context, node string, extra ...fields.Selector) ([]corev1.Pod, error) {
	sels := []fields.Selector{fields.OneTermEqualSelector("spec.nodeName", node)}
	if len(extra) == 0 {
		sels = append(sels,
			fields.OneTermNotEqualSelector("status.phase", string(corev1.PodSucceeded)),
			fields.OneTermNotEqualSelector("status.phase", string(corev1.PodFailed)))
	}
	sels = append(sels, extra...)
	list, err := c.cs.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: fields.AndSelectors(sels...).String()})
	if err != nil {
		return nil, fmt.Errorf("list pods on node %s: %w", node, err)
	}
	// The API already filtered by node. Checking again means a dropped selector
	// can never make the controller evict or delete pods on other nodes.
	pods := list.Items[:0]
	for _, p := range list.Items {
		if p.Spec.NodeName == node {
			pods = append(pods, p)
		}
	}
	return pods, nil
}

func (c *Client) evictable(p *corev1.Pod) bool {
	if p.Namespace == c.opts.PodNamespace && p.Name == c.opts.PodName {
		return false
	}
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, mirror := p.Annotations[mirrorPodAnnotation]; mirror {
		return false
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return false
		}
	}
	return true
}

// DeleteOwnPod deletes this controller's pod so its Deployment reschedules it
// elsewhere. It is the last step of a hand-off.
func (c *Client) DeleteOwnPod(ctx context.Context) error {
	if c.opts.PodNamespace == "" || c.opts.PodName == "" {
		return errors.New("own pod namespace and name are not set")
	}
	err := c.cs.CoreV1().Pods(c.opts.PodNamespace).Delete(ctx, c.opts.PodName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete own pod %s/%s: %w", c.opts.PodNamespace, c.opts.PodName, err)
	}
	return nil
}
