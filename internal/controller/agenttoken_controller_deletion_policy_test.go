// Copyright IBM Corp. 2022, 2025
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	appv1alpha2 "github.com/hashicorp/hcp-terraform-operator/api/v1alpha2"
)

func TestDeleteAgentToken_NilOrEmptyAgentPoolStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}

	cases := []struct {
		name      string
		agentPool *appv1alpha2.AgentPoolRef
	}{
		{
			name:      "nil Status.AgentPool does not panic and removes finalizer",
			agentPool: nil,
		},
		{
			name:      "empty Status.AgentPool.ID removes finalizer",
			agentPool: &appv1alpha2.AgentPoolRef{ID: ""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := &appv1alpha2.AgentToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "tok-test",
					Namespace:  "default",
					Finalizers: []string{agentTokenFinalizer},
				},
				Spec: appv1alpha2.AgentTokenSpec{
					DeletionPolicy: appv1alpha2.AgentTokenDeletionPolicyDestroy,
				},
				Status: appv1alpha2.AgentTokenStatus{
					AgentPool: tc.agentPool,
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(at).Build()
			r := &AgentTokenReconciler{
				Client:   c,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}
			inst := &agentTokenInstance{
				instance: *at.DeepCopy(),
				log:      logr.Discard(),
			}

			if err := r.deleteAgentToken(context.Background(), inst); err != nil {
				t.Fatalf("deleteAgentToken returned unexpected error: %v", err)
			}

			var updated appv1alpha2.AgentToken
			if err := c.Get(context.Background(), types.NamespacedName{Name: at.Name, Namespace: at.Namespace}, &updated); err != nil {
				t.Fatalf("failed to fetch updated AgentToken: %v", err)
			}
			if controllerutil.ContainsFinalizer(&updated, agentTokenFinalizer) {
				t.Fatalf("expected finalizer %q to be removed, still present: %v", agentTokenFinalizer, updated.Finalizers)
			}
		})
	}
}
