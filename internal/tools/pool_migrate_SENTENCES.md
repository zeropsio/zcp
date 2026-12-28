# Pool-migrate retire (`workflow_pool_migrate_retire.go`)

- PR-ONDISK — A retire record counts as saved only once the disk holds it, and a retire whose record is not saved goes no further. Breaks: after a power cut nothing names the bundle of a deleted dev service, and the next retire of that name writes over it.
