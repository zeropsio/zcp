# Error class (unit): zcp's one class of a failure — whether waiting can change it

Rule: zeropsio/zcp failures reach the agent with the source's own words and one class (`unreachable`, `refused`,
`failed`, or none for an arbitrary command's own exit); only `unreachable` is waited on, bounded. Owner:
`internal/platform/errors.go` (`ClassOf`, `WaitedOn`, `SSHExitCode`); its wait consumer `internal/ops/ssh_ready.go`.
Cases E1, E2, E4–E6, E10–E12 live in `internal/platform/errors_class_test.go`; E16 and E17 in `internal/platform/zerops_write_uncertain_test.go`; E3 and E7 in `internal/ops/ssh_ready_test.go`.

E1 — ssh's own exit 255 with "Connection refused" (a container stopping or starting) is unreachable, so a wait waits on it.
E2 — ssh's own exit 255 whose connect timed out (a container stopped or restarting) is unreachable, so a wait waits on it (lead decision 2026-11-16 22:35: a wrong wait costs one bound, a wrong refusal tells the agent to give up).
E3 — The readiness probe's non-255 exit (the platform's SSH admission refusal, exit 2) is refused and returned at once, with the platform's words.
E4 — An arbitrary command's own non-255 exit is passed on unclassified: zcp calls it neither unreachable, refused nor failed.
E5 — The platform's 5xx and 429 answers to a read, and its 429 to a write, are unreachable, so a wait waits on them (a write's 5xx is uncertain, E16).
E6 — The platform's 403 is refused: no wait spends its bound on it.
E7 — A readiness wait whose bound runs out says it waited the bound and carries the last cause verbatim.
E8 — Every tool error the agent receives carries the failure's class and, for an ssh failure, ssh's whole output (case in `internal/tools/convert_test.go`).
E9 — HQ not serving (no answer, 5xx, 429) is unreachable, and HQ's other no (a 4xx, or a push over the repository's limit) is refused, read through ClassOf (case in `internal/hq/client_class_test.go`).
E10 — A platform call whose connection ended mid-answer (EOF, unexpected EOF) is unreachable, so a wait waits on it.
E11 — A platform call whose TLS handshake timed out is unreachable, so a wait waits on it.
E12 — zcp's own refusal of its input (a PlatformError the API did not answer) is not called refused: only the API's own 4xx is.

E13 — A refusal of the platform that names fields keeps them in its words: each field and its reason follow the message. Breaks: "Invalid parameter provided." alone reaches the agent and the person, who cannot tell what to change.
E14 — A platform process that ended FAILED or CANCELED is an error of class failed whose words say what Zerops did not do, its id, action, status and reason in the diagnostic; any other process stays a success (case in `internal/tools/convert_test.go`). Breaks: the chat's work row shows the process as raw JSON, or a failed change reads as done.
E15 — An HQ refusal no caller worded reads "HQ refused this" with HQ's reason in words, never its log line, which the diagnostic keeps beside HQ's reason as apiCode; a caller's own words stay (case in `internal/tools/convert_test.go`). Breaks: the chat's work row reads "hq refused: 409 conflict (main_moved)".
E16 — A Zerops write whose answer was lost (a timeout, a connection that failed once open, a cancel, a 5xx, an answer that cannot be read) is uncertain: never transient and of no class, so no wait or retry sends it again; its words name the operation and its object and say to read the object's state before sending it again. Breaks: an agent told "Retry the operation" creates a second project, service, variable or token.
E18 — A Zerops refusal whose code alone says what to do (new processes paused, an unverified account, a service or project limit, the retired mount: field, a type version no longer active, a domain not in lowercase, a reserved port, a process past canceling) carries that next step in its suggestion, and says so where a retry is refused the same way; field detail Zerops sent follows it. Breaks: the agent reads "check the input parameters" and sends again a refusal that cannot pass.
E17 — A Zerops write that never left (no connection, no address) or that Zerops refused (a 4xx, 429 among them, but no 404 that names nothing: E20) keeps its own code and words, never uncertain: it was not done. Breaks: an agent told to read state first after a plain refusal looks for a change that cannot be there, or an unreachable Zerops is no longer waited on.
E19 — HQ's own failure (a 5xx) reads as HQ not answering, in the log line, in the words and to every reader that asks whether HQ is unavailable; it is no refusal, and a call HQ may have done is not sent again. A 4xx, and a 503 no_credential, stay HQ's no (case in `internal/hq/client_unserved_test.go`). Breaks: an agent told "HQ refused this" of a 502 gives up or asks a person for access nobody lost.
E20 — A 404 from Zerops means gone only when its code names what is missing (serviceStackNotFound, processNotFound). One with no code, the bare notFound, a code zcp does not know or no JSON at all could not be checked: it is transient, and a write it answers is uncertain. Breaks: a service that runs is taken for deleted, and its leases or records are dropped.
E21 — An HQ 5xx met while a repository is wired or a new part is stood up is told as HQ not answering, with the same step to send again (case in `internal/tools/hq_unserved_test.go`). Breaks: the agent is told to change what HQ's refusal names, and there is no refusal.
E22 — A production project Zerops could not be asked about keeps that failure, whatever its message says; only a settled not-found is told as the missing ADMIN role (case in `internal/tools/hq_unserved_test.go`). Breaks: a moment's outage sends the person to repair a role that is there.
E23 — A refused write of a hidden variable, new or replaced, in the Shared vault or a service's own, is told in Zerops' words and code without the value that was sent. Breaks: a secret stands in the agent's conversation and in the logs because Zerops quoted it.
E24 — A failed read of the log backend names its host and cause, never the address, whose query holds the access token (case in `internal/platform/logfetcher_test.go`). Breaks: a log token stands in the journal and in the agent's conversation.
