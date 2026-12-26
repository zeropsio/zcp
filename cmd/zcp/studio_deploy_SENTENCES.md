# zcp studio deploy

- STDEP-FAILED — A studio deploy whose version does not run at the end is an error naming the version and how it ended, and its address stays as it was. Breaks: the cockpit reads exit code 0 after a failed build and shows the person a preview that serves the old version or nothing.
