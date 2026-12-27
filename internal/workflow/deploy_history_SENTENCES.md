# A failed deploy's history

Lists the cases of `deploy_history_test.go`.

- DH-WORDS — A service not deployed yet and one Zerops calls failed, by any of its four failed words, carry the outcome of their last deploy; every other service says ok, and so does one whose deploys were not read. Breaks: a service whose container failed reports a healthy deploy, so its agent looks for the fault elsewhere.
- DH-RECOVER — A service with a failed deploy gets the failed-build guidance under each of Zerops' four failed words. Breaks: an agent beside a failed container gets no way to repair it.
