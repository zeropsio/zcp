# zcp init on a container the release loader owns

- INIT-LOADER — once the release loader owns the container, init's Mate step writes the Mate's environment and touches no unit: no zsc unit create, no start of today's masked server. Breaks: init recreates or starts zerops@mate over the loader's mask.
- INIT-LOADER-OFF — with ZCP_MATE_ENABLED false, init on a crossed container writes one `off` request into the loader's inbox. Breaks: turning the Mate off leaves its server running and updating.
- INIT-LOADER-ON — every init on a crossed container writes the request ZCP_MATE_ENABLED names, whatever state.json says, so the last init decides. Breaks: a Mate turned on again while its `off` still waits in the inbox stays off for good.
- INIT-LOADER-BORN — when this init installed the release loader into a container with no Mate (WithLoaderBorn), its Mate step writes the Mate's environment, creates no unit of today's and writes no request, though state.json is not there yet. Breaks: a birth gets today's zerops@mate beside the loader, or an on request on every birth.
- INIT-LOADER-BORN-RAN — the init that installed the release loader writes no request either when the loader's first run has already written state.json. Breaks: a birth queues an `on`, and with it a second run, whenever the first run is faster than init.
- INIT-LOADER-BIRTH-FAILED — when this init's birth of the loader failed, its Mate step creates no unit of today's, so the next start tries the birth again. Breaks: a failed birth leaves today's server installed and the container never reaches the loader.
- INIT-EDITOR — Container init turns the editor off for a Mate and restores it otherwise. A Mate skips trusted domains.
