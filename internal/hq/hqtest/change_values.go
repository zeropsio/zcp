package hqtest

// Protocol 2 literals from the Changes and Mate link contracts.
const (
	ChangeDraftWorking      = `{"draft":{"kind":"working"},"change":null}`
	ChangeDraftReady        = `{"draft":{"kind":"ready"},"change":null}`
	ChangeDraftAfterFailure = `{"draft":{"kind":"ready","note":"after failure"},"change":null}`
	ChangeDraftStopped      = `{"draft":{"kind":"ready","note":"stopped"},"change":null}`
	ChangeDraftUnavailable  = `{"draft":{"kind":"ready","note":"could not build"},"change":null}`
	ChangeDraftBuilding     = `{"draft":{"kind":"accepting","reason":"building"},"change":null}`
	ChangeDraftWaitOffline  = `{"draft":{"kind":"accepting","reason":"waiting","wait":"offline"},"change":null}`
	ChangeDraftWaitStage    = `{"draft":{"kind":"accepting","reason":"waiting","wait":"stage"},"change":null}`
	ChangeDraftRetry        = `{"draft":{"kind":"accepting","reason":"unavailable","retryAt":"2026-11-28T12:00:00Z"},"change":null}`
	ChangeDraftFailed       = `{"draft":{"kind":"failed"},"change":null}`
	ChangeDraftBlocked      = `{"draft":{"kind":"blocked","reason":"not your Mate"},"change":null}`
	ChangeMergedHere        = `{"draft":null,"change":{"kind":"merged","reason":"in Mate"}}`
	ChangeMergedGitHub      = `{"draft":null,"change":{"kind":"merged","reason":"on GitHub"}}`
	ChangeCarried           = `{"draft":null,"change":{"kind":"merged","reason":"as part of"}}`
	ChangeDropped           = `{"draft":null,"change":{"kind":"dropped","reason":"in Mate"}}`
	ChangeMergingClaimed    = `{"draft":null,"change":{"kind":"merging","reason":"claimed"}}`
	ChangeMergingUnknown    = `{"draft":null,"change":{"kind":"merging","reason":"unknown"}}`
	ChangeSendingPending    = `{"draft":null,"change":{"kind":"sending","reason":"pending"}}`
	ChangeSendingBehind     = `{"draft":null,"change":{"kind":"sending","reason":"behind"}}`
	ChangeSendingDiverged   = `{"draft":null,"change":{"kind":"sending","reason":"diverged"}}`
	ChangeConflict          = `{"draft":null,"change":{"kind":"conflict"}}`
	ChangeRebuildFailed     = `{"draft":null,"change":{"kind":"rebuild-failed"}}`
	ChangeGitHubChecks      = `{"draft":null,"change":{"kind":"github-wait","reason":"checks"}}`
	ChangeGitHubReview      = `{"draft":null,"change":{"kind":"github-wait","reason":"review"}}`
	ChangeNewerWork         = `{"draft":null,"change":{"kind":"newer-work"}}`
	ChangeMergeable         = `{"draft":null,"change":{"kind":"mergeable","notes":["main moved","checks state"]}}`
	ChangeDraftAndVersion   = `{"draft":{"kind":"ready"},"change":{"kind":"mergeable"}}`
	ChangeNeitherSide       = `{"draft":null,"change":null}`
	ChangeUnknownStanding   = `{"draft":null,"change":{"kind":"future-standing","note":"reported by HQ"}}`

	ChangeEditReady = `{"appId":"app","repo":"code","number":7,"branch":"feature","state":"open","head":"` + PreviewHead +
		`","revision":{"head":"` + PreviewHead + `","text":"text-1","state":"ready"},"standing":` + ChangeDraftReady +
		`,"may":[],"asks":false,"versions":[]}`
	ChangeLinkEntry      = `{"repo":"code","number":7,"branch":"feature","state":%q,"head":"` + PreviewHead + `","standing":%s%s}`
	ChangeLinkUnaccepted = `,"acceptedHead":null`
	ChangeLinkAccepted   = `,"acceptedHead":"` + PreviewMain + `","acceptedVersion":%d`
	ChangeLinkChecks     = `,"mergeability":"conflict","behind":true,"checks":"failing"`
)
