// Copyright IBM Corp. 2022, 2025
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	appv1alpha2 "github.com/hashicorp/hcp-terraform-operator/api/v1alpha2"
)

const (
	testNamespace  = "default"
	testSecretName = "target-secret"
)

func newTestAgentTokenInstance() *agentTokenInstance {
	return &agentTokenInstance{
		log: logr.Discard(),
		instance: appv1alpha2.AgentToken{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "this",
				Namespace: testNamespace,
				UID:       types.UID("agenttoken-uid"),
			},
			Spec: appv1alpha2.AgentTokenSpec{
				SecretName: testSecretName,
			},
			Status: appv1alpha2.AgentTokenStatus{
				AgentPool: &appv1alpha2.AgentPoolRef{ID: "apool-test", Name: "test-pool"},
			},
		},
	}
}

func newTestAgentTokenReconciler(t *testing.T, objs ...client.Object) *AgentTokenReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, appv1alpha2.AddToScheme(scheme))
	return &AgentTokenReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		Scheme: scheme,
	}
}

func controllerRef(owner metav1.Object) []metav1.OwnerReference {
	return []metav1.OwnerReference{
		*metav1.NewControllerRef(owner, appv1alpha2.GroupVersion.WithKind("AgentToken")),
	}
}

func unownedSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testSecretName,
			Namespace:   testNamespace,
			Annotations: map[string]string{"example.com/owner": "test-application"},
		},
		Data: map[string][]byte{"demo-key": []byte("original")},
	}
}

func getTestSecret(t *testing.T, r *AgentTokenReconciler) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{}
	require.NoError(t, r.Client.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: testSecretName}, s))
	return s
}

func TestCheckSecretOwnership(t *testing.T) {
	t.Parallel()
	at := newTestAgentTokenInstance()
	other := &appv1alpha2.AgentToken{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: types.UID("other-uid")}}

	tests := map[string]struct {
		secret  *corev1.Secret
		wantErr bool
	}{
		"ControlledByThisAgentToken": {
			secret:  &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: controllerRef(&at.instance)}},
			wantErr: false,
		},
		"NoController": {
			secret:  &corev1.Secret{},
			wantErr: true,
		},
		"ControlledByAnotherObject": {
			secret:  &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: controllerRef(other)}},
			wantErr: true,
		},
	}
	for n, c := range tests {
		t.Run(n, func(t *testing.T) {
			err := checkSecretOwnership(&at.instance, c.secret)
			assert.Equal(t, c.wantErr, err != nil, "err: %v", err)
		})
	}
}

func TestPreflightSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("SecretDoesNotExist", func(t *testing.T) {
		r := newTestAgentTokenReconciler(t)
		assert.NoError(t, r.preflightSecret(ctx, newTestAgentTokenInstance()))
	})

	t.Run("UnownedSecret", func(t *testing.T) {
		r := newTestAgentTokenReconciler(t, unownedSecret())
		assert.Error(t, r.preflightSecret(ctx, newTestAgentTokenInstance()))
	})

	t.Run("OwnedSecret", func(t *testing.T) {
		at := newTestAgentTokenInstance()
		s := unownedSecret()
		s.OwnerReferences = controllerRef(&at.instance)
		r := newTestAgentTokenReconciler(t, s)
		assert.NoError(t, r.preflightSecret(ctx, at))
	})
}

func TestWriteTokenToSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("RefusesUnownedSecret", func(t *testing.T) {
		r := newTestAgentTokenReconciler(t, unownedSecret())
		require.Error(t, r.writeTokenToSecret(ctx, newTestAgentTokenInstance(), "demo-key", "new-token"))

		s := getTestSecret(t, r)
		assert.Equal(t, []byte("original"), s.Data["demo-key"])
		assert.Equal(t, map[string]string{"example.com/owner": "test-application"}, s.Annotations)
		assert.Empty(t, s.OwnerReferences)
	})

	t.Run("RefusesSecretControlledByAnotherObject", func(t *testing.T) {
		other := &appv1alpha2.AgentToken{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: types.UID("other-uid")}}
		existing := unownedSecret()
		existing.OwnerReferences = controllerRef(other)
		r := newTestAgentTokenReconciler(t, existing)
		require.Error(t, r.writeTokenToSecret(ctx, newTestAgentTokenInstance(), "demo-key", "new-token"))

		s := getTestSecret(t, r)
		assert.Equal(t, []byte("original"), s.Data["demo-key"])
		assert.Equal(t, types.UID("other-uid"), s.OwnerReferences[0].UID)
	})

	t.Run("CreatesNewSecret", func(t *testing.T) {
		at := newTestAgentTokenInstance()
		r := newTestAgentTokenReconciler(t)
		require.NoError(t, r.writeTokenToSecret(ctx, at, "token-a", "new-token"))

		s := getTestSecret(t, r)
		assert.True(t, metav1.IsControlledBy(s, &at.instance))
		assert.Equal(t, []byte("new-token"), s.Data["token-a"])
		assert.Equal(t, "apool-test", s.Annotations["app.terraform.io/agent-pool-id"])
		assert.Equal(t, "test-pool", s.Annotations["app.terraform.io/agent-pool-name"])
	})

	t.Run("UpdatesOwnedSecretAndKeepsOtherAnnotationsAndKeys", func(t *testing.T) {
		at := newTestAgentTokenInstance()
		existing := unownedSecret()
		existing.OwnerReferences = controllerRef(&at.instance)
		r := newTestAgentTokenReconciler(t, existing)
		require.NoError(t, r.writeTokenToSecret(ctx, at, "token-a", "new-token"))

		s := getTestSecret(t, r)
		assert.Equal(t, []byte("new-token"), s.Data["token-a"])
		assert.Equal(t, []byte("original"), s.Data["demo-key"])
		assert.Equal(t, "test-application", s.Annotations["example.com/owner"])
		assert.Equal(t, "apool-test", s.Annotations["app.terraform.io/agent-pool-id"])
	})
}
