# zcp init on a container the release loader owns

- INIT-LOADER — once the release loader owns the container, init's Mate step writes the Mate's environment and touches no unit: no zsc unit create, no start of today's masked server. Breaks: init recreates or starts zerops@mate over the loader's mask.
