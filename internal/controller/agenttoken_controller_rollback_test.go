// Copyright IBM Corp. 2022, 2025
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	tfc "github.com/hashicorp/go-tfe"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newRollbackTestInstance returns an instance whose HCP Terraform client talks to a fake server.
// The handler gets every DELETE request for the token; other requests get the minimum NewClient needs.
func newRollbackTestInstance(t *testing.T, onDelete func(w http.ResponseWriter, calls int32)) (*agentTokenInstance, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete {
			onDelete(w, atomic.AddInt32(&calls, 1))
			return
		}
		w.Header().Set("TFP-API-Version", "2.5")
		w.Header().Set("TFP-AppName", "HCP Terraform")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	c, err := tfc.NewClient(&tfc.Config{Address: srv.URL, Token: "test"})
	require.NoError(t, err)

	at := newTestAgentTokenInstance()
	at.tfClient = HCPTerraformClient{Client: c}
	return at, &calls
}

func TestRollbackToken(t *testing.T) {
	t.Parallel()
	r := &AgentTokenReconciler{}

	t.Run("DeletesTokenWithCancelledContext", func(t *testing.T) {
		at, calls := newRollbackTestInstance(t, func(w http.ResponseWriter, _ int32) {
			w.WriteHeader(http.StatusNoContent)
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		assert.NoError(t, r.rollbackToken(ctx, at, "at-123"))
		assert.Equal(t, int32(1), atomic.LoadInt32(calls))
	})

	t.Run("RetriesAfterTransientFailure", func(t *testing.T) {
		at, calls := newRollbackTestInstance(t, func(w http.ResponseWriter, n int32) {
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})

		assert.NoError(t, r.rollbackToken(context.Background(), at, "at-123"))
		assert.Equal(t, int32(2), atomic.LoadInt32(calls))
	})

	t.Run("TreatsMissingTokenAsDeleted", func(t *testing.T) {
		at, calls := newRollbackTestInstance(t, func(w http.ResponseWriter, _ int32) {
			w.WriteHeader(http.StatusNotFound)
		})

		assert.NoError(t, r.rollbackToken(context.Background(), at, "at-123"))
		assert.Equal(t, int32(1), atomic.LoadInt32(calls))
	})
}
