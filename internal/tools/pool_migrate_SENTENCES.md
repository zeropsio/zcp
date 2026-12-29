# Pool-migrate retire (`workflow_pool_migrate_retire.go`)

- PR-ONDISK — A retire record counts as saved only once the disk holds it, and a retire whose record is not saved goes no further. Breaks: after a power cut nothing names the bundle of a deleted dev service, and the next retire of that name writes over it.
- PR-LAUNCHTOKEN — A retire is refused while a launch still needs the token staged on a service it deletes, and the refusal names the launch and how to close it. Breaks: the token goes with the dev service, and the launch can be neither confirmed nor reset.
- PR-LAUNCHSTARTED — A launch that starts while a retire runs, or is staging its token, stops the retire before it deletes the service; one only previewed does not. Breaks: the token of the new launch goes with the service, and that launch can be neither closed nor reset.
