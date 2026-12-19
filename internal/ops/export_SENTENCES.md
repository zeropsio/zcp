# Export

- EX-REDACTED — A project export names each env value the platform returned REDACTED (`project.vault.KEY`, `services[host].vault.KEY`) with a notice that Zerops hid it, that it is not the real value and that it must be set; a service export says the same in a comment above its YAML; an export without one carries neither. Breaks: a Mate takes the YAML for re-importable and makes secrets whose value is the text REDACTED.
