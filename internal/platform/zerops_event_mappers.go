package platform

import (
	"time"

	"github.com/zeropsio/zerops-go/dto/output"
)

func mapEsAppVersionEvent(av output.EsAppVersion) AppVersionEvent {
	event := AppVersionEvent{
		ID:             av.Id.TypedString().String(),
		ProjectID:      av.ProjectId.TypedString().String(),
		ServiceStackID: av.ServiceStackId.TypedString().String(),
		Source:         av.Source.String(),
		Status:         ReadVersionStatus(av.Status.String()),
		Sequence:       av.Sequence.Native(),
		Created:        av.Created.Format(time.RFC3339Nano),
		LastUpdate:     av.LastUpdate.Format(time.RFC3339Nano),
	}

	event.Build = mapAppVersionBuild(av.Build)

	return event
}

func mapAppVersionBuild(build *output.AppVersionBuild) *BuildInfo {
	if build == nil {
		return nil
	}
	bi := &BuildInfo{}
	hasBuild := false
	if ssid, ok := build.ServiceStackId.Get(); ok {
		v := ssid.TypedString().String()
		bi.ServiceStackID = &v
		hasBuild = true
	}
	if name, ok := build.ServiceStackName.Get(); ok {
		v := name.String()
		bi.ServiceStackName = &v
		hasBuild = true
	}
	if tv, ok := build.ServiceStackTypeVersionId.Get(); ok {
		v := tv.Native()
		bi.ServiceStackTypeVersionID = &v
		hasBuild = true
	}
	if ps, ok := build.PipelineStart.Get(); ok {
		v := ps.Format(time.RFC3339Nano)
		bi.PipelineStart = &v
		hasBuild = true
	}
	if pf, ok := build.PipelineFinish.Get(); ok {
		v := pf.Format(time.RFC3339Nano)
		bi.PipelineFinish = &v
		hasBuild = true
	}
	if pf, ok := build.PipelineFailed.Get(); ok {
		v := pf.Format(time.RFC3339Nano)
		bi.PipelineFailed = &v
		hasBuild = true
	}
	if ccs, ok := build.ContainerCreationStart.Get(); ok {
		v := ccs.Format(time.RFC3339Nano)
		bi.ContainerCreationStart = &v
		hasBuild = true
	}
	if sd, ok := build.StartDate.Get(); ok {
		v := sd.Format(time.RFC3339Nano)
		bi.StartDate = &v
		hasBuild = true
	}
	if ed, ok := build.EndDate.Get(); ok {
		v := ed.Format(time.RFC3339Nano)
		bi.EndDate = &v
		hasBuild = true
	}
	if cs, ok := build.CacheSnapshotId.Get(); ok {
		v := cs.TypedString().String()
		bi.CacheSnapshotID = &v
		hasBuild = true
	}
	if hasBuild {
		return bi
	}
	return nil
}
