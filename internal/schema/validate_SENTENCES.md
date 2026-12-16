# The import validator (`validate_jsonschema.go`)

- IV-NESTED — The import validator accepts the shape the published import schema defines: scaling nested under `verticalAutoscaling` and an object storage with no version and its `objectStorageSize`. Breaks: every tier zcp composes is refused against the schema, so no recipe is ever proposed.
