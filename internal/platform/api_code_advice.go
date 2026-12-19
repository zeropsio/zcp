package platform

// apiCodeAdvice is the next step for a Zerops refusal whose code alone says
// what to do (errors_SENTENCES.md E18). Without it the agent reads only
// "check the input parameters" and sends a refusal that cannot pass again.
// Codes from zerops-go errorCode; words from the code and the Zerops docs.
//
//nolint:gochecknoglobals // value-only lookup table.
var apiCodeAdvice = map[string]string{
	"createProcessPaused": "Zerops has paused new processes for this account, so a retry is refused the same way. " +
		"Tell the person: the account owner resolves it in the Zerops GUI (billing, or Zerops support), then retry",
	"createProcessClientNotVerified": "This Zerops account is not verified, so Zerops starts no process for it and a retry is refused the same way. " +
		"Tell the person: the account owner verifies the account in the Zerops GUI, then retry",
	"clientServiceStackCountLimitExceeded": "The account has reached its limit of services, so a retry is refused the same way. " +
		"Delete a service nobody uses, or the account owner asks Zerops support to raise the limit",
	"clientServiceStackCountLimitExceededTopUp": "The account has reached the service limit of an account without credit, so a retry is refused the same way. " +
		"Tell the person: the account owner tops up credit in the Zerops GUI, which raises the limit",
	"clientProjectCountLimitExceeded": "The account has reached its limit of projects, so a retry is refused the same way. " +
		"Delete a project nobody uses, or the account owner asks Zerops support to raise the limit",
	"clientProjectCountLimitExceededTopUp": "The account has reached the project limit of an account without credit, so a retry is refused the same way. " +
		"Tell the person: the account owner tops up credit in the Zerops GUI, which raises the limit",
	"yamlMountDeprecated": "Shared storage is retired and Zerops no longer accepts the mount: field. " +
		"Drop mount: from the YAML; for files give the app a local-storage service mounted with run.volume in zerops.yaml, or object storage",
	"serviceStackTypeVersionIsNotActive": "Zerops no longer supports this type version. " +
		"Pick an active version (zerops_knowledge lists them, e.g. deno@2 for deno@2.0.0) and send the YAML again",
	"publicHttpRoutingDomainNameNotLowercase": "Zerops takes domain names in lowercase only: write the domain in lowercase and send it again",
	"publicPortRoutingReservedPort":           "Zerops reserves this port for itself: pick another public port and send it again",
	"processCannotBeCanceled": "This process can no longer be canceled. " +
		"Wait for it to end (zerops_events), then act on what it did",
}
