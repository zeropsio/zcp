# A variable's write and delete (`env.go`)

- EW-REFUSED — A write that Zerops refuses leaves the value the key had, in the Shared vault and a service's own, also a hidden one: nothing is deleted before the new value is stored. Breaks: a key a person pasted once is gone after a refused replacement, and nobody can read it back.
- EW-PREFIX — A set or a delete that Zerops refuses part way names beside the error the keys it stored or deleted before, and a delete that names a key nobody holds deletes nothing. Breaks: the agent hears of a refusal alone, and nothing is restarted for the values that did change.
- EW-EMPTY — A stored empty value is marked empty in the answer, and any other is not. Breaks: a variable set empty closes the request for its value, and the person is never asked again.
- EW-YAML — A set of a variable that zerops.yaml's run.envVariables owns is refused with a pointer to that file. Breaks: the agent reads "read only" and does not learn where the value is changed.
