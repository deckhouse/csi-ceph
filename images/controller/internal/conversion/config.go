/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package conversion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextensionsv1typed "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	sdsconversion "github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/webhookserver"
)

const (
	webhookNamespace   = "d8-csi-ceph"
	webhookName        = "webhooks"
	caFileName         = "ca.crt"
	podCAChecksum      = "checksum/ca"
	rotationAnnotation = "csi-ceph.storage.deckhouse.io/ca-rotation-started-at"
	rotationGrace      = 10 * time.Minute
	rotationLeadTime   = 15 * time.Second
	podCAEnv           = "POD_WEBHOOK_CA_CHECKSUM"
)

var crdNames = []string{
	"cephclusterconnections.storage.deckhouse.io",
	"cephstorageclasses.storage.deckhouse.io",
}

type writer struct {
	client apiextensionsclient.Interface
	caPath string
	pods   kubernetes.Interface
	log    logr.Logger
}

type bootstrap struct {
	client   apiextensionsclient.Interface
	caPath   string
	activeCA []byte
	serving  *atomic.Bool
	log      logr.Logger
}

type readiness struct {
	client  apiextensionsclient.Interface
	ca      []byte
	serving *atomic.Bool
}

func (r *writer) NeedLeaderElection() bool { return true }

func (r *bootstrap) NeedLeaderElection() bool { return false }

func Register(mgr manager.Manager) error {
	opts, enabled, err := webhookserver.OptionsFromEnv()
	if err != nil {
		return fmt.Errorf("configure conversion server: %w", err)
	}
	if !enabled {
		return errors.New("WEBHOOKS_BIND_ADDRESS is required for conversion")
	}
	cert, ca, err := servingCertificate(opts.CertDir, os.Getenv(podCAEnv))
	if err != nil {
		return err
	}
	client, err := apiextensionsclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("create apiextensions client: %w", err)
	}
	pods, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("create core client: %w", err)
	}
	objects, err := dynamic.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("create storage migration client: %w", err)
	}
	path := filepath.Join(opts.CertDir, caFileName)
	serving := &atomic.Bool{}
	log := mgr.GetLogger().WithName("conversion")
	initializer := &bootstrap{client: client, caPath: path, activeCA: ca, serving: serving, log: log}
	// The reconcilers use v1alpha1 while objects are stored as v1alpha2, so
	// their informers sync only once conversion works. Start the manager and
	// its liveness probe while preparing conversion, but keep the TLS endpoint
	// gated until the active CA is published for both CRDs.
	// A running replica keeps its certificate while the Secret changes.
	// Without GetCertificate controller-runtime would reload it independently
	// of CA publication and the Deployment rollout.
	opts.TLSOpts = append(opts.TLSOpts, func(config *tls.Config) {
		config.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			if !serving.Load() {
				return nil, errors.New("waiting for conversion CA publication")
			}
			return &cert, nil
		}
	})
	if err := webhookserver.Add(mgr, opts, map[string]http.Handler{sdsconversion.Path: routes()}); err != nil {
		return fmt.Errorf("register conversion server: %w", err)
	}
	if err := mgr.Add(initializer); err != nil {
		return fmt.Errorf("add conversion bootstrap: %w", err)
	}
	if err := mgr.Add(&writer{client: client, caPath: path, pods: pods, log: log}); err != nil {
		return fmt.Errorf("add conversion writer: %w", err)
	}
	if err := mgr.Add(&migrator{
		crds: client.ApiextensionsV1().CustomResourceDefinitions(), objects: objects,
		caPath: path, firstPass: make(map[string]string), log: log,
	}); err != nil {
		return fmt.Errorf("add storage migrator: %w", err)
	}
	checker := &readiness{client: client, ca: ca, serving: serving}
	if err := mgr.AddReadyzCheck("conversion", checker.readyCheck); err != nil {
		return fmt.Errorf("add conversion readiness check: %w", err)
	}
	return nil
}

func servingCertificate(dir, expectedCA string) (tls.Certificate, []byte, error) {
	// The kubelet swaps ..data atomically. Read all three files from the
	// same revision rather than crossing a Secret update between reads.
	revision, err := filepath.EvalSymlinks(filepath.Join(dir, "..data"))
	if err != nil {
		if !os.IsNotExist(err) {
			return tls.Certificate{}, nil, fmt.Errorf("locate mounted conversion certificate: %w", err)
		}
		revision = dir
	}
	ca, err := readCA(filepath.Join(revision, caFileName))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	if expectedCA == "" || caHash(ca) != expectedCA {
		return tls.Certificate{}, nil, errors.New("mounted conversion CA does not match the controller Pod revision")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(revision, "tls.crt"), filepath.Join(revision, "tls.key"))
	return cert, ca, err
}

func initialize(ctx context.Context, client apiextensionsclient.Interface, ca []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	crds := client.ApiextensionsV1().CustomResourceDefinitions()
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		ready := true
		for _, name := range crdNames {
			if err := ensureBundle(ctx, client, name, ca); err != nil {
				return false, err
			}
			crd, err := crds.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			bundle := existingBundle(crd)
			if bytes.Equal(bundle, ca) {
				continue
			}
			started := rotationStarted(crd, bundle)
			if started == nil {
				if err := markRotation(ctx, crds, crd, bundle); err != nil {
					if apierrors.IsConflict(err) {
						return false, nil
					}
					return false, err
				}
			}
			// Give HA API servers time to observe the dual trust bundle
			// before a replacement replica begins to serve the new keypair.
			ready = ready && started != nil && time.Since(*started) >= rotationLeadTime
		}
		return ready, nil
	})
}

func (r *bootstrap) Start(ctx context.Context) error {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if !r.serving.Load() {
			if err := initialize(ctx, r.client, r.activeCA); err != nil {
				r.log.Error(err, "unable to initialize CRD conversion")
			} else {
				r.serving.Store(true)
			}
		} else if err := r.reconcile(ctx); err != nil {
			r.log.Error(err, "unable to bootstrap CRD conversion")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (r *writer) Start(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := r.reconcile(ctx); err != nil {
			r.log.Error(err, "unable to ensure CRD conversion")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (r *bootstrap) reconcile(ctx context.Context) error {
	return ensureForCA(ctx, r.client, r.caPath, false, nil)
}

func (r *writer) reconcile(ctx context.Context) error {
	return ensureForCA(ctx, r.client, r.caPath, true, r.pods)
}

func readCA(caPath string) ([]byte, error) {
	ca, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read conversion CA: %w", err)
	}
	if len(bytes.TrimSpace(ca)) == 0 {
		return nil, errors.New("empty conversion CA")
	}
	return ca, nil
}

func ensureForCA(ctx context.Context, client apiextensionsclient.Interface, caPath string, leader bool, pods kubernetes.Interface) error {
	ca, err := readCA(caPath)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range crdNames {
		if err := ensureBundle(ctx, client, name, ca); err != nil {
			errs = append(errs, err)
			continue
		}
		if leader {
			if err := prunePreviousCA(ctx, client, pods, name, ca); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func ensureBundle(ctx context.Context, client apiextensionsclient.Interface, name string, ca []byte) error {
	crds := client.ApiextensionsV1().CustomResourceDefinitions()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		crd, err := crds.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		bundle := existingBundle(crd)
		if configuredForCA(crd, ca) {
			return nil
		}
		if !bytes.Contains(bundle, ca) {
			bundle = append(bundle, ca...)
		}
		return patchConversion(ctx, crds, crd, bundle)
	})
}

func prunePreviousCA(ctx context.Context, client apiextensionsclient.Interface, pods kubernetes.Interface, name string, ca []byte) error {
	crds := client.ApiextensionsV1().CustomResourceDefinitions()
	crd, err := crds.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	started := rotationStarted(crd, existingBundle(crd))
	if started == nil || time.Since(*started) < rotationGrace {
		if started == nil && !bytes.Equal(existingBundle(crd), ca) {
			return markRotation(ctx, crds, crd, existingBundle(crd))
		}
		return nil
	}
	bundle := existingBundle(crd)
	if !bytes.Contains(bundle, ca) {
		return nil
	}
	if !bytes.Equal(bundle, ca) {
		ready, err := allLivePodsUseCA(ctx, pods, caHash(ca))
		if err != nil {
			return err
		}
		if !ready {
			return nil
		}
		if err := patchConversion(ctx, crds, crd, ca); err != nil {
			return err
		}
	}
	updated, err := crds.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return clearRotation(ctx, crds, updated)
}

func patchConversion(ctx context.Context, crds apiextensionsv1typed.CustomResourceDefinitionInterface, crd *extv1.CustomResourceDefinition, bundle []byte) error {
	port := int32(443)
	path := sdsconversion.Path
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"resourceVersion": crd.ResourceVersion},
		"spec": map[string]any{"conversion": map[string]any{
			"strategy": extv1.WebhookConverter,
			"webhook": map[string]any{
				"conversionReviewVersions": []string{"v1"},
				"clientConfig": map[string]any{
					"url": nil, "caBundle": bundle,
					"service": map[string]any{
						"namespace": webhookNamespace, "name": webhookName,
						"port": port, "path": path,
					},
				},
			},
		}},
	})
	if err != nil {
		return err
	}
	_, err = crds.Patch(ctx, crd.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func caHash(ca []byte) string {
	sum := sha256.Sum256(ca)
	return hex.EncodeToString(sum[:])
}

func allLivePodsUseCA(ctx context.Context, pods kubernetes.Interface, hash string) (bool, error) {
	if pods == nil {
		return false, nil
	}
	list, err := pods.CoreV1().Pods(webhookNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=controller",
	})
	if err != nil {
		return false, err
	}
	considered := 0
	for _, pod := range list.Items {
		if pod.DeletionTimestamp != nil && time.Since(pod.DeletionTimestamp.Time) > rotationGrace {
			continue
		}
		running := pod.Status.Phase == corev1.PodRunning
		if !running {
			continue
		}
		considered++
		if pod.Annotations[podCAChecksum] != hash {
			return false, nil
		}
	}
	return considered > 0, nil
}

func existingBundle(crd *extv1.CustomResourceDefinition) []byte {
	if crd.Spec.Conversion != nil && crd.Spec.Conversion.Webhook != nil && crd.Spec.Conversion.Webhook.ClientConfig != nil {
		return append([]byte(nil), crd.Spec.Conversion.Webhook.ClientConfig.CABundle...)
	}
	return nil
}

func configuredForCA(crd *extv1.CustomResourceDefinition, ca []byte) bool {
	if crd == nil || crd.Spec.Conversion == nil || crd.Spec.Conversion.Webhook == nil || crd.Spec.Conversion.Webhook.ClientConfig == nil {
		return false
	}
	bundle := crd.Spec.Conversion.Webhook.ClientConfig.CABundle
	configured := sdsconversion.Webhook{
		Namespace: webhookNamespace, Name: webhookName, CABundle: bundle,
	}
	return configured.Configured(crd) && bytes.Contains(bundle, ca)
}

type rotationState struct {
	Bundle string    `json:"bundle"`
	At     time.Time `json:"at"`
}

func rotationStarted(crd *extv1.CustomResourceDefinition, bundle []byte) *time.Time {
	if value := crd.Annotations[rotationAnnotation]; value != "" {
		var state rotationState
		if json.Unmarshal([]byte(value), &state) == nil && state.Bundle == caHash(bundle) {
			return &state.At
		}
	}
	return nil
}

func markRotation(ctx context.Context, crds apiextensionsv1typed.CustomResourceDefinitionInterface, crd *extv1.CustomResourceDefinition, bundle []byte) error {
	state, _ := json.Marshal(rotationState{Bundle: caHash(bundle), At: time.Now().UTC()})
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": crd.ResourceVersion,
		"annotations":     map[string]string{rotationAnnotation: string(state)},
	}})
	_, err := crds.Patch(ctx, crd.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func clearRotation(ctx context.Context, crds apiextensionsv1typed.CustomResourceDefinitionInterface, crd *extv1.CustomResourceDefinition) error {
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": crd.ResourceVersion,
		"annotations":     map[string]any{rotationAnnotation: nil},
	}})
	_, err := crds.Patch(ctx, crd.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func (r *readiness) readyCheck(req *http.Request) error {
	return r.check(req.Context())
}

func (r *readiness) check(ctx context.Context) error {
	if !r.serving.Load() {
		return errors.New("waiting for conversion CA publication")
	}
	for _, name := range crdNames {
		crd, err := r.client.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !configuredForCA(crd, r.ca) {
			return fmt.Errorf("conversion is not configured for %s", name)
		}
	}
	return nil
}
