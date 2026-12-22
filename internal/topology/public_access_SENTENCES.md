# Public access

- PA-RECONCILE — A runtime with a zcp enable stamp and a disabled subdomain becomes private on the first reconciliation after its last custom domain is removed, and the same observation leaves every reconciled record stable.
- PA-PORTLESS — A record zcp stamped, whose subdomain is off while the running version has no HTTP port, loses its stamp and keeps its intent. Breaks: Zerops switches the subdomain off when a version without a port goes live, zcp records that as a person's choice, and the next version with a port never gets a public address.
