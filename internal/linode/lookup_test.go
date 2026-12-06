package linode

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linode/linodego/v3"
)

type fakeAPI struct {
	byID    map[int]linodego.Instance
	all     []linodego.Instance
	getErr  error
	listErr error

	gets, lists int
	filter      string
}

func (f *fakeAPI) GetInstance(_ context.Context, id int) (*linodego.Instance, error) {
	f.gets++
	if f.getErr != nil {
		return nil, f.getErr
	}
	i, ok := f.byID[id]
	if !ok {
		return nil, &linodego.Error{Code: http.StatusNotFound, Message: "Not found"}
	}
	return &i, nil
}

func (f *fakeAPI) ListInstances(_ context.Context, o *linodego.ListOptions) ([]linodego.Instance, error) {
	f.lists++
	f.filter = o.Filter
	return f.all, f.listErr
}

func inst(id int, label string) linodego.Instance { return linodego.Instance{ID: id, Label: label} }

func TestResolveByProviderID(t *testing.T) {
	api := &fakeAPI{byID: map[int]linodego.Instance{7: inst(7, "node-a")}}
	got, err := resolve(context.Background(), api, "node-a", "linode://7")
	if err != nil || got.ID != 7 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if api.lists != 0 {
		t.Errorf("listed instances %d times, want none", api.lists)
	}
}

func TestResolveByLabel(t *testing.T) {
	api := &fakeAPI{all: []linodego.Instance{inst(7, "node-a")}}
	got, err := resolve(context.Background(), api, "node-a", "")
	if err != nil || got.ID != 7 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if api.gets != 0 {
		t.Errorf("get by id called %d times, want none", api.gets)
	}
	if want := `{"label":"node-a"}`; api.filter != want {
		t.Errorf("filter = %s, want %s", api.filter, want)
	}
}

func TestResolveErrors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name       string
		api        *fakeAPI
		providerID string
		is         error
		contains   string
	}{
		{"providerID points to deleted linode", &fakeAPI{}, "linode://7", ErrNotFound, "id 7"},
		{"providerID label differs from node", &fakeAPI{byID: map[int]linodego.Instance{7: inst(7, "other")}}, "linode://7", ErrMismatch, `"other"`},
		{"get fails", &fakeAPI{getErr: boom}, "linode://7", boom, ""},
		{"not a linode providerID", &fakeAPI{}, "aws:///i-123", nil, "unsupported providerID"},
		{"bad id", &fakeAPI{}, "linode://abc", nil, "invalid providerID"},
		{"zero id", &fakeAPI{}, "linode://0", nil, "invalid providerID"},
		{"negative id", &fakeAPI{}, "linode://-3", nil, "invalid providerID"},
		{"label not found", &fakeAPI{}, "", ErrNotFound, "node-a"},
		{"label lookup ignores inexact server matches", &fakeAPI{all: []linodego.Instance{inst(1, "node-ab")}}, "", ErrNotFound, ""},
		{"duplicate labels", &fakeAPI{all: []linodego.Instance{inst(1, "node-a"), inst(2, "node-a")}}, "", ErrMismatch, "2 linodes"},
		{"list fails", &fakeAPI{listErr: boom}, "", boom, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolve(context.Background(), tt.api, "node-a", tt.providerID)
			if err == nil {
				t.Fatalf("got %+v, want error", got)
			}
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("err = %v, want it to wrap %v", err, tt.is)
			}
			if !strings.Contains(err.Error(), tt.contains) {
				t.Errorf("err = %q, want it to contain %q", err, tt.contains)
			}
		})
	}
}

func TestResolveAPIErrorIsNotNotFound(t *testing.T) {
	api := &fakeAPI{getErr: &linodego.Error{Code: http.StatusInternalServerError, Message: "oops"}}
	_, err := resolve(context.Background(), api, "node-a", "linode://7")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, a server error must not look like a missing Linode", err)
	}
}
