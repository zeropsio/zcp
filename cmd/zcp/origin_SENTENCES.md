# zcp origin

- ORIGIN-TELL — zcp origin answered --repo --url --json answers the Mate's tell by exit code: 0 with {repo, url, ended}, ended false when told again; 3 with {refused} for a GitHub address; 1 with {error, code} for bad usage (docs/mate-contract.md, The origin tell). Breaks: the Mate server cannot tell an ended ask from a refusal or a failure, and retries or gives up wrongly.
