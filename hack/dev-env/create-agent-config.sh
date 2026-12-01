#!/bin/bash

# Copyright 2025 The argocd-agent Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -eo pipefail

RECREATE="$1"

SCRIPTPATH="$( cd -- "$(dirname "$0")" >/dev/null 2>&1 ; pwd -P )"
BASEPATH="$( cd -- "$(dirname "$0")/../.." >/dev/null 2>&1 ; pwd -P )"
AGENTCTL=${BASEPATH}/dist/argocd-agentctl
KUBECTL=$(which kubectl)
OPENSSL=$(which openssl)

source ${SCRIPTPATH}/utility.sh
source ${SCRIPTPATH}/namespaces.sh

export ARGOCD_AGENT_PRINCIPAL_CONTEXT=vcluster-control-plane
export ARGOCD_AGENT_PRINCIPAL_NAMESPACE=${ARGOCD_PRINCIPAL_NAMESPACE}

if test "${ARGOCD_AGENT_IN_CLUSTER}" = ""; then
	IPADDR=$(ip r show default | sed -e 's,.*\ src\ ,,' | sed -e 's,\ metric.*$,,')
	ARGOCD_AGENT_GRPC_SVC=$IPADDR
	ARGOCD_AGENT_GRPC_SAN="--ip 127.0.0.1,${IPADDR}"
	ARGOCD_AGENT_RESOURCE_PROXY=${IPADDR}
	ARGOCD_AGENT_RESOURCE_PROXY_SAN="--ip 127.0.0.1,${IPADDR}"
else
	ARGOCD_AGENT_GRPC_SVC=$(getExternalLoadBalancerIP ${ARGOCD_AGENT_PRINCIPAL_CONTEXT} ${ARGOCD_PRINCIPAL_NAMESPACE} argocd-agent-principal)
	# OpenShift/AWS LoadBalancers often expose a hostname instead of an IP.
	if [[ "$ARGOCD_AGENT_GRPC_SVC" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; then
		ARGOCD_AGENT_GRPC_SAN="--ip 127.0.0.1,${ARGOCD_AGENT_GRPC_SVC}"
	else
		ARGOCD_AGENT_GRPC_SAN="--ip 127.0.0.1 --dns ${ARGOCD_AGENT_GRPC_SVC}"
	fi
	ARGOCD_AGENT_RESOURCE_PROXY=argocd-agent-resource-proxy
	ARGOCD_AGENT_RESOURCE_PROXY_SAN="--dns ${ARGOCD_AGENT_RESOURCE_PROXY}"
fi

if ! test -x ${AGENTCTL}; then
	echo "Please build argocd-agentctl first by running 'make cli'" >&2
	exit 1
fi

echo "[*] Initializing PKI"
if ! ${AGENTCTL} pki inspect >/dev/null 2>&1; then
	${AGENTCTL} pki init
	echo "  -> PKI initialized."
else
	echo "  -> Reusing existing agent PKI."
fi

echo "[*] Creating principal TLS configuration"
${AGENTCTL} pki issue principal --upsert \
	--principal-namespace ${ARGOCD_PRINCIPAL_NAMESPACE} \
	${ARGOCD_AGENT_GRPC_SAN}
echo "  -> Principal TLS config created."

echo "[*] Creating resource proxy TLS configuration"
${AGENTCTL} pki issue resource-proxy --upsert \
	--principal-namespace ${ARGOCD_PRINCIPAL_NAMESPACE} \
	${ARGOCD_AGENT_RESOURCE_PROXY_SAN}
echo "  -> Resource proxy TLS config created."

JWT_SECRET=$(${KUBECTL} --context "${ARGOCD_AGENT_PRINCIPAL_CONTEXT}" -n "${ARGOCD_PRINCIPAL_NAMESPACE}" get secret argocd-agent-jwt --ignore-not-found -o name)
if test -z "$JWT_SECRET"; then
	echo "[*] Creating JWT signing key and secret"
	${AGENTCTL} jwt create-key
fi

SHARED_CLIENT_SECRET=$(${KUBECTL} --context "${ARGOCD_AGENT_PRINCIPAL_CONTEXT}" -n "${ARGOCD_PRINCIPAL_NAMESPACE}" get secret argocd-agent-shared-client-tls --ignore-not-found -o name)
if test -z "$SHARED_CLIENT_SECRET"; then
	echo "[*] Creating shared resource proxy client certificate"
	${AGENTCTL} pki issue shared-client
fi

AGENTS="agent-managed agent-autonomous"
for agent in ${AGENTS}; do
	# Determine agent namespace based on agent name
	if [[ $agent == "agent-managed" ]]; then
		AGENT_NS=${ARGOCD_MANAGED_NAMESPACE}
	else
		AGENT_NS=${ARGOCD_AUTONOMOUS_NAMESPACE}
	fi

	echo "[*] Creating configuration for agent ${agent}"
	if test "$RECREATE" = "--recreate"; then
		echo "  -> Deleting existing cluster secret, if it exists"
		kubectl --context ${ARGOCD_AGENT_PRINCIPAL_CONTEXT} -n ${ARGOCD_AGENT_PRINCIPAL_NAMESPACE} delete --ignore-not-found secret cluster-${agent}
	fi
	if ! ${AGENTCTL} agent inspect ${agent} >/dev/null 2>&1; then
		echo "  -> Creating cluster secret for agent configuration"
		${AGENTCTL} agent create ${agent} \
			--resource-proxy-server ${ARGOCD_AGENT_RESOURCE_PROXY}:9090
	else
		echo "  -> Reusing existing cluster secret for agent configuration"
	fi
	echo "  -> Creating mTLS client certificate and key"
	${AGENTCTL} pki propagate --agent-context vcluster-${agent} --agent-namespace ${AGENT_NS} -f
	${AGENTCTL} pki issue agent ${agent} --agent-context vcluster-${agent} --agent-namespace ${AGENT_NS} --upsert
done
