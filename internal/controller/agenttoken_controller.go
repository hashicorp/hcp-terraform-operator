// Copyright IBM Corp. 2022, 2025
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	tfc "github.com/hashicorp/go-tfe"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	appv1alpha2 "github.com/hashicorp/hcp-terraform-operator/api/v1alpha2"
	"github.com/hashicorp/hcp-terraform-operator/internal/pointer"
	"github.com/hashicorp/hcp-terraform-operator/internal/slice"
	"github.com/hashicorp/hcp-terraform-operator/version"
)

const (
	// rollbackTimeout is the total time allowed for deleting a token after a failed Secret write
	rollbackTimeout = 30 * time.Second
	// rollbackAttempts is the number of times the token deletion is tried.
	rollbackAttempts = 4
)

// AgentTokenReconciler reconciles a AgentToken object
type AgentTokenReconciler struct {
	client.Client
	Recorder record.EventRecorder
	Scheme   *runtime.Scheme
}

type agentTokenInstance struct {
	instance appv1alpha2.AgentToken

	log      logr.Logger
	tfClient HCPTerraformClient
}

//+kubebuilder:rbac:groups=apt.terraform.io,resources=agenttokens,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apt.terraform.io,resources=agenttokens/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apt.terraform.io,resources=agenttokens/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=create;list;update;watch;patch

func (r *AgentTokenReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	t := agentTokenInstance{}

	t.log = log.Log.WithValues("agenttoken", req.NamespacedName)
	t.log.Info("Agent Token Controller", "msg", "new reconciliation event")

	err := r.Client.Get(ctx, req.NamespacedName, &t.instance)
	if err != nil {
		// 'Not found' error occurs when an object is removed from the Kubernetes
		// No actions are required in this case
		if kerrors.IsNotFound(err) {
			t.log.Info("Agent Token Controller", "msg", "the instance was removed no further action is required")
			return doNotRequeue()
		}
		t.log.Error(err, "Agent Token Controller", "msg", "get instance object")
		return requeueAfter(requeueInterval)
	}

	t.log.Info("Spec Validation", "msg", "validating instance object spec")
	if err := t.instance.ValidateSpec(); err != nil {
		t.log.Error(err, "Spec Validation", "msg", "spec is invalid, exit from reconciliation")
		r.Recorder.Event(&t.instance, corev1.EventTypeWarning, "SpecValidation", err.Error())
		return doNotRequeue()
	}
	t.log.Info("Spec Validation", "msg", "spec is valid")

	if needToAddFinalizer(&t.instance, agentTokenFinalizer) {
		err := r.addFinalizer(ctx, &t.instance)
		if err != nil {
			t.log.Error(err, "Agent Token Controller", "msg", fmt.Sprintf("failed to add finalizer %s to the object", agentTokenFinalizer))
			r.Recorder.Eventf(&t.instance, corev1.EventTypeWarning, "AddFinalizer", "Failed to add finalizer %s to the object", agentTokenFinalizer)
			return requeueOnErr(err)
		}
		t.log.Info("Agent Token Controller", "msg", fmt.Sprintf("successfully added finalizer %s to the object", agentTokenFinalizer))
		r.Recorder.Eventf(&t.instance, corev1.EventTypeNormal, "AddFinalizer", "Successfully added finalizer %s to the object", agentTokenFinalizer)
	}

	err = r.getTerraformClient(ctx, &t)
	if err != nil {
		t.log.Error(err, "Agent Token Controller", "msg", "failed to get HCP Terraform client")
		r.Recorder.Event(&t.instance, corev1.EventTypeWarning, "TerraformClient", "Failed to get HCP Terraform Client")
		return requeueAfter(requeueInterval)
	}

	err = r.reconcileToken(ctx, &t)
	if err != nil {
		t.log.Error(err, "Agent Token Controller", "msg", "Reconcile Agent Token")
		r.Recorder.Event(&t.instance, corev1.EventTypeWarning, "ReconcileAgentToken", "Failed to Reconcile Agent Token")
		return requeueAfter(requeueInterval)
	}
	t.log.Info("Agent Token Controller", "msg", "successfully reconcilied agent token")
	r.Recorder.Event(&t.instance, corev1.EventTypeNormal, "ReconcileAgentToken", "Successfully reconcilied agent token")

	return requeueAfter(AgentTokenSyncPeriod)
}

func (r *AgentTokenReconciler) addFinalizer(ctx context.Context, instance *appv1alpha2.AgentToken) error {
	controllerutil.AddFinalizer(instance, agentTokenFinalizer)

	return r.Update(ctx, instance)
}

func (r *AgentTokenReconciler) getTerraformClient(ctx context.Context, t *agentTokenInstance) error {
	nn := types.NamespacedName{
		Namespace: t.instance.Namespace,
		Name:      t.instance.Spec.Token.SecretKeyRef.Name,
	}
	token, err := secretKeyRef(ctx, r.Client, nn, t.instance.Spec.Token.SecretKeyRef.Key)
	if err != nil {
		return err
	}

	httpClient := tfc.DefaultConfig().HTTPClient
	insecure := false

	if v, ok := os.LookupEnv("TFC_TLS_SKIP_VERIFY"); ok {
		insecure, err = strconv.ParseBool(v)
		if err != nil {
			return err
		}
	}

	if insecure {
		t.log.Info("Reconcile Agent Token", "msg", "client configured to skip TLS certificate verifications")
	}

	httpClient.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: insecure}

	config := &tfc.Config{
		Token:      token,
		HTTPClient: httpClient,
		Headers: http.Header{
			"User-Agent": []string{version.UserAgent},
		},
	}
	t.tfClient.Client, err = tfc.NewClient(config)

	return err
}

// SetupWithManager sets up the controller with the Manager.
func (r *AgentTokenReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&appv1alpha2.AgentToken{}).
		WithEventFilter(predicate.Or(genericPredicates())).
		Complete(r)
}

func (r *AgentTokenReconciler) removeFinalizer(ctx context.Context, t *agentTokenInstance) error {
	controllerutil.RemoveFinalizer(&t.instance, agentTokenFinalizer)

	err := r.Update(ctx, &t.instance)
	if err != nil {
		t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("failed to remove finalizer %s", agentTokenFinalizer))
		r.Recorder.Eventf(&t.instance, corev1.EventTypeWarning, "RemoveAgentToken", "Failed to remove finalizer %s", agentTokenFinalizer)
	}

	return err
}

func (r *AgentTokenReconciler) getAgentPoolIDByName(ctx context.Context, t *agentTokenInstance) (*tfc.AgentPool, error) {
	spec := t.instance.Spec.AgentPool.Name

	listOpts := &tfc.AgentPoolListOptions{
		Query: spec,
		ListOptions: tfc.ListOptions{
			PageSize: MaxPageSize,
		},
	}
	for {
		agentPoolIDs, err := t.tfClient.Client.AgentPools.List(ctx, t.instance.Spec.Organization, listOpts)
		if err != nil {
			return nil, err
		}
		for _, a := range agentPoolIDs.Items {
			if a.Name == spec {
				return a, nil
			}
		}
		if agentPoolIDs.NextPage == 0 {
			break
		}
		listOpts.PageNumber = agentPoolIDs.NextPage
	}

	return nil, fmt.Errorf("agent pool ID not found for agent pool name %q", spec)
}

func (r *AgentTokenReconciler) getAgentPoolID(ctx context.Context, t *agentTokenInstance) (*tfc.AgentPool, error) {
	specAgentPool := t.instance.Spec.AgentPool

	if specAgentPool.Name != "" {
		t.log.Info("Reconcile Agent Pool", "msg", "getting agent pool ID by name")
		return r.getAgentPoolIDByName(ctx, t)
	}

	t.log.Info("Reconcile Agent Pool", "msg", "getting agent pool ID from the spec.AgentPool.ID")

	return t.tfClient.Client.AgentPools.Read(ctx, specAgentPool.ID)
}

func (r *AgentTokenReconciler) getAgentPool(ctx context.Context, t *agentTokenInstance) (*tfc.AgentPool, error) {
	spec := t.instance.Spec.AgentPool

	if spec.Name != "" {
		t.log.Info("Reconcile Agent Token", "msg", "getting agent pool by name")
		return r.getAgentPoolIDByName(ctx, t)
	}

	t.log.Info("Reconcile Agent Token", "msg", "getting agent pool by ID")
	return r.getAgentPoolID(ctx, t)
}

func (r *AgentTokenReconciler) updateStatusAgentPool(ctx context.Context, t *agentTokenInstance) error {
	pool, err := r.getAgentPool(ctx, t)
	if err != nil {
		return err
	}

	t.instance.Status.AgentPool = &appv1alpha2.AgentPoolRef{
		ID:   pool.ID,
		Name: pool.Name,
	}

	return nil
}

func (r *AgentTokenReconciler) listAgentTokens(ctx context.Context, t *agentTokenInstance) (map[string]string, error) {
	if t.instance.Status.AgentPool == nil {
		if err := r.updateStatusAgentPool(ctx, t); err != nil {
			return nil, err
		}
	}
	m := make(map[string]string)
	tokens, err := t.tfClient.Client.AgentTokens.List(ctx, t.instance.Status.AgentPool.ID)
	if err == tfc.ErrResourceNotFound {
		if err := r.updateStatusAgentPool(ctx, t); err != nil {
			return nil, err
		}
		tokens, err := t.tfClient.Client.AgentTokens.List(ctx, t.instance.Status.AgentPool.ID)
		if err != nil {
			return nil, err
		}
		for _, token := range tokens.Items {
			m[token.ID] = token.Description
		}
		return m, err
	}
	for _, token := range tokens.Items {
		m[token.ID] = token.Description
	}

	return m, err
}

func (r *AgentTokenReconciler) createToken(ctx context.Context, t *agentTokenInstance, name string) error {
	nn := types.NamespacedName{
		Namespace: t.instance.Namespace,
		Name:      t.instance.Spec.SecretName,
	}
	// Refuse before any HCP Terraform side effect
	if err := r.preflightSecret(ctx, t); err != nil {
		t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("refusing to write to secret=%q namespace=%q", nn.Name, nn.Namespace))
		r.Recorder.Event(&t.instance, corev1.EventTypeWarning, "SecretOwnership", err.Error())
		return err
	}
	t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("creating a new agent token %q", name))
	at, err := t.tfClient.Client.AgentTokens.Create(ctx, t.instance.Status.AgentPool.ID, tfc.AgentTokenCreateOptions{
		Description: &name,
	})
	if err != nil {
		t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("failed to create a new token %q", name))
		return err
	}
	t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("successfully created a new agent token %q %q", name, at.ID))
	if err := r.writeTokenToSecret(ctx, t, at.Description, at.Token); err != nil {
		t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("unable to create key=%q in secret=%q namespace=%q", name, nn.Name, nn.Namespace))
		r.Recorder.Event(&t.instance, corev1.EventTypeWarning, "SecretWrite", err.Error())
		// Roll back so the new token is not left live and untracked.
		if derr := r.rollbackToken(ctx, t, at.ID); derr != nil {
			t.log.Error(derr, "Reconcile Agent Token", "msg", fmt.Sprintf("failed to roll back agent token %q, delete it manually", at.ID))
			r.Recorder.Eventf(&t.instance, corev1.EventTypeWarning, "ReconcileAgentToken", "Failed to roll back agent token %s, delete it manually", at.ID)
		}
		return err
	}
	t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("successfully created key=%q in secret=%q namespace=%q", name, nn.Name, nn.Namespace))

	t.instance.Status.AgentTokens = append(t.instance.Status.AgentTokens, &appv1alpha2.AgentAPIToken{
		Name:       at.Description,
		ID:         at.ID,
		CreatedAt:  pointer.PointerOf(at.CreatedAt.Unix()),
		LastUsedAt: pointer.PointerOf(at.LastUsedAt.Unix()),
	})

	return nil
}

// rollbackToken deletes a just-created token, retrying with its own timeout so a cancelled reconcile context cannot block cleanup
func (r *AgentTokenReconciler) rollbackToken(ctx context.Context, t *agentTokenInstance, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()

	backoff := wait.Backoff{Steps: rollbackAttempts, Duration: time.Second, Factor: 2}
	return retry.OnError(backoff, func(error) bool { return true }, func() error {
		err := t.tfClient.Client.AgentTokens.Delete(ctx, id)
		if err == tfc.ErrResourceNotFound {
			return nil
		}
		return err
	})
}

func (r *AgentTokenReconciler) removeToken(ctx context.Context, t *agentTokenInstance, id string) error {
	for i, token := range t.instance.Status.AgentTokens {
		if token.ID == id {
			err := t.tfClient.Client.AgentTokens.Delete(ctx, id)
			if err != nil && err != tfc.ErrResourceNotFound {
				t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("failed to remove token %q", id))
				return err
			}
			s := &corev1.Secret{}
			nn := types.NamespacedName{
				Namespace: t.instance.Namespace,
				Name:      t.instance.Spec.SecretName,
			}
			t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("remove key=%q from in secret=%q namespace=%q", id, nn.Name, nn.Namespace))
			if err := r.Client.Get(ctx, nn, s); err != nil {
				if kerrors.IsNotFound(err) {
					t.instance.Status.AgentTokens = slice.RemoveFromSlice(t.instance.Status.AgentTokens, i)
					return nil
				}
				t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("failed to get secret=%q namespace=%q", nn.Name, nn.Namespace))
				return err
			}
			if !metav1.IsControlledBy(s, &t.instance) {
				t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("secret=%q namespace=%q is not controlled by this AgentToken, leaving it untouched", nn.Name, nn.Namespace))
				t.instance.Status.AgentTokens = slice.RemoveFromSlice(t.instance.Status.AgentTokens, i)
				return nil
			}
			// The optimistic lock fails the patch if the Secret changed after the ownership check
			patch := client.MergeFromWithOptions(s.DeepCopy(), client.MergeFromWithOptimisticLock{})
			delete(s.Data, token.Name)
			if err := r.Client.Patch(ctx, s, patch); err != nil {
				t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("unable to remove key=%q in secret=%q namespace=%q", token.Name, nn.Name, nn.Namespace))
				return err
			}
			t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("successfully removed key=%q in secret=%q namespace=%q", token.Name, nn.Name, nn.Namespace))
			t.instance.Status.AgentTokens = slice.RemoveFromSlice(t.instance.Status.AgentTokens, i)
			return nil
		}
	}
	return nil
}

func (r *AgentTokenReconciler) reconcileToken(ctx context.Context, t *agentTokenInstance) error {
	t.log.Info("Reconcile Agent Token", "msg", "reconciling agent token")

	// verify whether the Kubernetes object has been marked as deleted and if so delete the tokens
	if isDeletionCandidate(&t.instance, agentTokenFinalizer) {
		t.log.Info("Reconcile Agent Token", "msg", "object marked as deleted, need to delete tokens first")
		r.Recorder.Event(&t.instance, corev1.EventTypeNormal, "ReconcileAgentToken", "Object marked as deleted, need to delete tokens first")
		return r.deleteAgentToken(ctx, t)
	}

	tokens, err := r.listAgentTokens(ctx, t)
	if err != nil {
		return err
	}

	statusTokens := make(map[string]string, len(t.instance.Status.AgentTokens))
	for _, token := range t.instance.Status.AgentTokens {
		statusTokens[token.Name] = token.ID
	}

	// Clean up.
	for _, token := range t.instance.Spec.AgentTokens {
		if tokenID, ok := statusTokens[token.Name]; ok {
			delete(statusTokens, token.Name)
			if _, ok := tokens[tokenID]; ok {
				delete(tokens, tokenID)
				continue
			}
			if err := r.removeToken(ctx, t, tokenID); err != nil {
				return err
			}
		}
		if err := r.createToken(ctx, t, token.Name); err != nil {
			return err
		}
	}
	for _, id := range statusTokens {
		if err := r.removeToken(ctx, t, id); err != nil {
			return err
		}
	}

	switch t.instance.Spec.ManagementPolicy {
	case appv1alpha2.AgentTokenManagementPolicyMerge:
		// This remains no-op.
	case appv1alpha2.AgentTokenManagementPolicyOwner:
		for id := range tokens {
			t.log.Info("Reconcile Agent Token", "msg", fmt.Sprintf("removing agent token %q", id))
			err := t.tfClient.Client.AgentTokens.Delete(ctx, id)
			if err != nil && err != tfc.ErrResourceNotFound {
				t.log.Error(err, "Reconcile Agent Token", "msg", fmt.Sprintf("failed to remove agent token %q", id))
				return err
			}
			if err := r.removeToken(ctx, t, id); err != nil {
				return err
			}
		}
	}

	t.instance.Status.ObservedGeneration = t.instance.Generation

	return r.Status().Update(ctx, &t.instance)
}

// checkSecretOwnership returns nil only if the Secret is controlled by the owner AgentToken
func checkSecretOwnership(owner *appv1alpha2.AgentToken, s *corev1.Secret) error {
	if metav1.IsControlledBy(s, owner) {
		return nil
	}
	if ref := metav1.GetControllerOf(s); ref != nil {
		return fmt.Errorf("secret %q is controlled by %s %q, not by this AgentToken", s.Name, ref.Kind, ref.Name)
	}
	return fmt.Errorf("secret %q already exists and is not managed by this AgentToken", s.Name)
}

// preflightSecret rejects an existing Secret that this AgentToken does not control, before any token is created
func (r *AgentTokenReconciler) preflightSecret(ctx context.Context, t *agentTokenInstance) error {
	s := &corev1.Secret{}
	nn := types.NamespacedName{Namespace: t.instance.Namespace, Name: t.instance.Spec.SecretName}
	if err := r.Client.Get(ctx, nn, s); err != nil {
		if kerrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return checkSecretOwnership(&t.instance, s)
}

// writeTokenToSecret saves a token in the Secret, only if the Secret is new or controlled by this AgentToken
func (r *AgentTokenReconciler) writeTokenToSecret(ctx context.Context, t *agentTokenInstance, key, token string) error {
	nn := types.NamespacedName{Namespace: t.instance.Namespace, Name: t.instance.Spec.SecretName}

	s := &corev1.Secret{}
	exists := true
	if err := r.Client.Get(ctx, nn, s); err != nil {
		if !kerrors.IsNotFound(err) {
			return err
		}
		exists = false
		s = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name}}
	}

	if exists {
		if err := checkSecretOwnership(&t.instance, s); err != nil {
			return err
		}
	}

	if err := controllerutil.SetControllerReference(&t.instance, s, r.Scheme); err != nil {
		return err
	}

	// Merge, do not replace, so other annotations survive.
	if s.Annotations == nil {
		s.Annotations = make(map[string]string)
	}
	s.Annotations["app.terraform.io/agent-pool-id"] = t.instance.Status.AgentPool.ID
	s.Annotations["app.terraform.io/agent-pool-name"] = t.instance.Status.AgentPool.Name

	if s.Data == nil {
		s.Data = make(map[string][]byte)
	}
	s.Data[key] = []byte(token)

	if !exists {
		return r.Client.Create(ctx, s) // AlreadyExists if another writer won the race
	}
	return r.Client.Update(ctx, s) // Conflict if the Secret changed since Get
}
