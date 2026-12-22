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

package webhookcerts

import tlscertificate "github.com/deckhouse/module-sdk/common-hooks/tls-certificate"

var _ = tlscertificate.RegisterInternalTLSHookEM(tlscertificate.GenSelfSignedTLSHookConf{
	CommonCACanonicalName: "csi-ceph-webhooks",
	CN:                    "webhooks",
	TLSSecretName:         "webhooks-https-certs",
	Namespace:             "d8-csi-ceph",
	SANs: tlscertificate.DefaultSANs([]string{
		"webhooks",
		"webhooks.d8-csi-ceph",
		"webhooks.d8-csi-ceph.svc",
		"%CLUSTER_DOMAIN%://webhooks.d8-csi-ceph.svc",
	}),
	FullValuesPathPrefix: "csiCeph.internal.customWebhookCert",
})
