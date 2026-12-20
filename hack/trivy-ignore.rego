package trivy

import rego.v1

# Narrow AVD exception: KSV-0114 on the operator's own manager ClusterRole only.
# Owner: @thegorangers
# Tracking: https://github.com/thegorangers/migraine-operator/pull/46
# Expires: 2027-01-18
#
# Reason: open-policy-agent/cert-controller injects the serving CA bundle into
# the two operator-owned admission webhook configurations at runtime. Its
# informer requires unscoped list/watch, while update/patch are restricted via
# resourceNames to migraine-operator-{mutating,validating}-webhook-configuration.
# Trivy v0.70.0's KSV-0114 check does not evaluate resourceNames, so this policy
# ignores ONLY a resourceNames-scoped KSV-0114 rule on manager-role (and rejects
# any other ClusterRole or unscoped write). Because Trivy truncates the cause
# snippet before trailing rule keys on large files, hack/scan-manifests.sh
# parses the rendered YAML first and enforces the exact resourceNames + verbs
# contract ({update, patch} only). Any other ClusterRole, unscoped write,
# broadened verb, or other AVD check (KSV-0014, KSV-0118, etc.) remains fatal.
# Once the expiry timestamp passes, the exception stops applying and fails closed.
exception_expires_ns := time.parse_ns("2006-01-02", "2027-01-18")

ignore if {
	time.now_ns() < exception_expires_ns
	input.ID == "KSV-0114"
	startswith(input.Message, "ClusterRole 'migraine-operator-manager-role' should not have access")
	code := concat("\n", [line.Content | some line in input.CauseMetadata.Code.Lines])
	contains(code, "resourceNames:")
	not contains(code, "- create")
	not contains(code, "- delete")
	not contains(code, "- deletecollection")
	not contains(code, "- impersonate")
	not regex.match(`(?m)^\s*-\s*["']?\*["']?\s*$`, code)
}
