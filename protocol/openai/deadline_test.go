package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/daptin/llmgateway/contract"
)

type deadlineAuthenticator struct {
	deadline time.Time
	called   bool
}

func (a *deadlineAuthenticator) Authenticate(ctx context.Context, _ string) (contract.Principal, error) {
	a.called = true
	a.deadline, _ = ctx.Deadline()
	return contract.Principal{}, errors.New("stop after observing request context")
}

func TestMetadataRequestDeadlines(t *testing.T) {
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/models"},
		{http.MethodGet, "/v1/models/model"},
		{http.MethodGet, "/v1/responses/response"},
		{http.MethodDelete, "/v1/responses/response"},
		{http.MethodPost, "/v1/files"},
		{http.MethodGet, "/v1/files"},
		{http.MethodGet, "/v1/files/file"},
		{http.MethodGet, "/v1/files/file/content"},
		{http.MethodDelete, "/v1/files/file"},
		{http.MethodPost, "/v1/batches"},
		{http.MethodGet, "/v1/batches"},
		{http.MethodGet, "/v1/batches/batch"},
		{http.MethodPost, "/v1/batches/batch/cancel"},
	} {
		for _, timeout := range []time.Duration{0, 50 * time.Millisecond, 3 * time.Minute} {
			t.Run(route.method+" "+route.path+"/"+timeout.String(), func(t *testing.T) {
				auth := &deadlineAuthenticator{}
				h, err := NewHandler(&fakeEngine{}, auth, Options{Files: &fakeFileStore{}, Batches: &fakeBatchStore{}, TotalRequestTimeout: timeout})
				if err != nil {
					t.Fatal(err)
				}
				before := time.Now()
				perform(h, route.method, route.path, "", "key")
				after := time.Now()
				want := timeout
				if want == 0 {
					want = 2 * time.Minute
				}
				if !auth.called || auth.deadline.Before(before.Add(want)) || auth.deadline.After(after.Add(want)) {
					t.Fatalf("request deadline=%v, want %v after entry (auth called=%v)", auth.deadline, want, auth.called)
				}
			})
		}
	}
}

func TestEarlierRequestDeadlineIsPreserved(t *testing.T) {
	for _, timeout := range []time.Duration{0, 3 * time.Minute} {
		auth := &deadlineAuthenticator{}
		h, err := NewHandler(&fakeEngine{}, auth, Options{TotalRequestTimeout: timeout})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		request := httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer key")
		h.ServeHTTP(httptest.NewRecorder(), request)
		want, _ := ctx.Deadline()
		cancel()
		if !auth.called || !auth.deadline.Equal(want) {
			t.Fatalf("incoming deadline=%v, got %v", want, auth.deadline)
		}
	}
}
