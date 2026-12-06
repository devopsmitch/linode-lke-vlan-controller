package linode

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/linode/linodego/v3"
)

var (
	ErrNotFound = errors.New("linode not found")
	ErrMismatch = errors.New("linode does not match node")
)

// InstanceAPI is the part of linodego.Client that Resolve uses.
type InstanceAPI interface {
	GetInstance(ctx context.Context, linodeID int) (*linodego.Instance, error)
	ListInstances(ctx context.Context, opts *linodego.ListOptions) ([]linodego.Instance, error)
}

var _ InstanceAPI = (*linodego.Client)(nil)

// Resolve finds the Linode behind a Kubernetes node. The node's providerID
// (linode://<id>) is exact, so it is used when present. LKE names nodes after
// their Linode, so a providerID that points at a Linode with a different label
// is refused rather than trusted. Without a providerID it looks up the label.
func Resolve(ctx context.Context, api InstanceAPI, nodeName, providerID string) (*linodego.Instance, error) {
	if providerID == "" {
		return byLabel(ctx, api, nodeName)
	}
	id, err := parseProviderID(providerID)
	if err != nil {
		return nil, err
	}
	inst, err := api.GetInstance(ctx, id)
	if linodego.IsNotFound(err) {
		return nil, fmt.Errorf("%w: id %d from providerID of node %s", ErrNotFound, id, nodeName)
	}
	if err != nil {
		return nil, fmt.Errorf("get linode %d: %w", id, err)
	}
	if inst.Label != nodeName {
		return nil, fmt.Errorf("%w: providerID points to linode %d labelled %q, node is %q", ErrMismatch, id, inst.Label, nodeName)
	}
	return inst, nil
}

func parseProviderID(s string) (int, error) {
	rest, ok := strings.CutPrefix(s, "linode://")
	if !ok {
		return 0, fmt.Errorf("unsupported providerID %q", s)
	}
	id, err := strconv.Atoi(rest)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid providerID %q", s)
	}
	return id, nil
}

func byLabel(ctx context.Context, api InstanceAPI, label string) (*linodego.Instance, error) {
	f := linodego.Filter{}
	f.AddField(linodego.Eq, "label", label)
	b, err := f.MarshalJSON()
	if err != nil {
		return nil, err
	}
	all, err := api.ListInstances(ctx, &linodego.ListOptions{Filter: string(b)})
	if err != nil {
		return nil, fmt.Errorf("list linodes labelled %q: %w", label, err)
	}
	// Don't rely on the server filter being exact.
	var match []linodego.Instance
	for _, i := range all {
		if i.Label == label {
			match = append(match, i)
		}
	}
	switch len(match) {
	case 0:
		return nil, fmt.Errorf("%w: no linode labelled %q", ErrNotFound, label)
	case 1:
		return &match[0], nil
	}
	return nil, fmt.Errorf("%w: %d linodes labelled %q", ErrMismatch, len(match), label)
}
