package wsHandler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pixlise/core/v5/api/dbCollections"
	"github.com/pixlise/core/v5/api/ws/wsHelpers"
	"github.com/pixlise/core/v5/core/errorwithstatus"
	"github.com/pixlise/core/v5/core/utils"
	protos "github.com/pixlise/core/v5/generated-protos"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const workspaceAutomationRunStaleSec = 2 * 60 * 60

func getWorkspaceAutomation(ctx context.Context, id string, hctx wsHelpers.HandlerContext) (*protos.WorkspaceAutomation, error) {
	if err := wsHelpers.CheckStringField(&id, "Id", 1, wsHelpers.IdFieldMaxLength); err != nil {
		return nil, err
	}

	result := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationsName).FindOne(ctx, bson.M{"_id": id})
	if result.Err() != nil {
		if result.Err() == mongo.ErrNoDocuments {
			return nil, errorwithstatus.MakeNotFoundError(id)
		}
		return nil, result.Err()
	}

	automation := &protos.WorkspaceAutomation{}
	if err := result.Decode(automation); err != nil {
		return nil, err
	}
	return automation, nil
}

func HandleWorkspaceAutomationListReq(req *protos.WorkspaceAutomationListReq, hctx wsHelpers.HandlerContext) (*protos.WorkspaceAutomationListResp, error) {
	ctx := context.TODO()
	cursor, err := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationsName).Find(ctx, bson.M{})
	if err != nil {
		return nil, err
	}

	automations := []*protos.WorkspaceAutomation{}
	if err := cursor.All(ctx, &automations); err != nil {
		return nil, err
	}

	for _, automation := range automations {
		wsHelpers.PrepareWorkspaceAutomationForClient(automation, hctx.Svcs)
	}

	sort.Slice(automations, func(i, j int) bool {
		return strings.ToLower(automations[i].Name) < strings.ToLower(automations[j].Name)
	})

	return &protos.WorkspaceAutomationListResp{Automations: automations}, nil
}

func HandleWorkspaceAutomationWriteReq(req *protos.WorkspaceAutomationWriteReq, hctx wsHelpers.HandlerContext) (*protos.WorkspaceAutomationWriteResp, error) {
	ctx := context.TODO()

	automation := req.Automation
	if automation == nil {
		return nil, errorwithstatus.MakeBadRequestError(errors.New("Automation must be set"))
	}

	automation.Name = strings.TrimSpace(automation.Name)
	if err := wsHelpers.CheckStringField(&automation.Name, "Name", 1, wsHelpers.WorkspaceAutomationNameMaxLength); err != nil {
		return nil, err
	}
	if err := wsHelpers.CheckStringField(&automation.Description, "Description", 0, wsHelpers.WorkspaceAutomationDescriptionMaxLength); err != nil {
		return nil, err
	}
	if err := wsHelpers.CheckStringField(&automation.TemplateWorkspaceId, "TemplateWorkspaceId", 1, wsHelpers.WorkspaceAutomationNameMaxLength); err != nil {
		return nil, err
	}
	if err := wsHelpers.CheckStringField(&automation.ScanTitleFilter, "ScanTitleFilter", 0, wsHelpers.WorkspaceAutomationNameMaxLength); err != nil {
		return nil, err
	}
	if len(automation.ReplaceScanIds) <= 0 {
		return nil, errorwithstatus.MakeBadRequestError(errors.New("At least one scan to replace must be specified"))
	}
	for _, scanId := range automation.ReplaceScanIds {
		if err := wsHelpers.CheckStringField(&scanId, "ReplaceScanIds", 1, wsHelpers.IdFieldMaxLength); err != nil {
			return nil, err
		}
	}

	if _, err := wsHelpers.CheckObjectAccess(false, automation.TemplateWorkspaceId, protos.ObjectType_OT_SCREEN_CONFIG, hctx); err != nil {
		return nil, err
	}

	now := uint32(hctx.Svcs.TimeStamper.GetTimeNowSec())
	coll := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationsName)

	if len(automation.Id) <= 0 {
		automation.Id = hctx.Svcs.IDGen.GenObjectID()
		automation.CreatorUserId = hctx.SessUser.User.Id
		automation.CreatedUnixSec = now
		automation.ModifiedUnixSec = now
		// Template is uploaded separately once we have an id
		automation.PptxTemplateName = ""

		if _, err := coll.InsertOne(ctx, automation); err != nil {
			return nil, err
		}
	} else {
		existing, err := getWorkspaceAutomation(ctx, automation.Id, hctx)
		if err != nil {
			return nil, err
		}

		automation.CreatorUserId = existing.CreatorUserId
		automation.CreatedUnixSec = existing.CreatedUnixSec
		automation.PptxTemplateName = existing.PptxTemplateName
		automation.ModifiedUnixSec = now

		if _, err := coll.ReplaceOne(ctx, bson.M{"_id": automation.Id}, automation); err != nil {
			return nil, err
		}
	}

	wsHelpers.PrepareWorkspaceAutomationForClient(automation, hctx.Svcs)
	return &protos.WorkspaceAutomationWriteResp{Automation: automation}, nil
}

func HandleWorkspaceAutomationDeleteReq(req *protos.WorkspaceAutomationDeleteReq, hctx wsHelpers.HandlerContext) (*protos.WorkspaceAutomationDeleteResp, error) {
	ctx := context.TODO()

	automation, err := getWorkspaceAutomation(ctx, req.Id, hctx)
	if err != nil {
		return nil, err
	}

	if len(automation.PptxTemplateName) > 0 {
		fs, bucket := wsHelpers.GetScanFileStore(hctx.Svcs)
		if err := fs.DeleteObject(bucket, wsHelpers.GetWorkspaceAutomationTemplatePath(automation.Id)); err != nil && !fs.IsNotFoundError(err) {
			hctx.Svcs.Log.Errorf("Failed to delete template for workspace automation %v: %v", automation.Id, err)
		}
	}

	if _, err := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationRunsName).DeleteMany(ctx, bson.M{"automationid": automation.Id}); err != nil {
		return nil, err
	}

	if _, err := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationsName).DeleteOne(ctx, bson.M{"_id": automation.Id}); err != nil {
		return nil, err
	}

	return &protos.WorkspaceAutomationDeleteResp{}, nil
}

func HandleWorkspaceAutomationRunListReq(req *protos.WorkspaceAutomationRunListReq, hctx wsHelpers.HandlerContext) (*protos.WorkspaceAutomationRunListResp, error) {
	ctx := context.TODO()
	filter := bson.M{}

	if len(req.ScanId) > 0 {
		if err := wsHelpers.CheckStringField(&req.ScanId, "ScanId", 1, wsHelpers.IdFieldMaxLength); err != nil {
			return nil, err
		}
		if _, err := wsHelpers.CheckObjectAccess(false, req.ScanId, protos.ObjectType_OT_SCAN, hctx); err != nil {
			return nil, err
		}
		filter["scanid"] = req.ScanId
	} else if !hctx.SessUser.Permissions["PIXLISE_ADMIN"] {
		return nil, errorwithstatus.MakeUnauthorisedError(errors.New("ScanId must be specified"))
	}

	if len(req.AutomationId) > 0 {
		filter["automationid"] = req.AutomationId
	}

	cursor, err := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationRunsName).Find(ctx, filter)
	if err != nil {
		return nil, err
	}

	runs := []*protos.WorkspaceAutomationRun{}
	if err := cursor.All(ctx, &runs); err != nil {
		return nil, err
	}

	for _, run := range runs {
		wsHelpers.PrepareWorkspaceAutomationRunForClient(run, hctx.Svcs)
	}

	sort.Slice(runs, func(i, j int) bool {
		return runs[i].StartedUnixSec > runs[j].StartedUnixSec
	})

	return &protos.WorkspaceAutomationRunListResp{Runs: runs}, nil
}

func HandleWorkspaceAutomationRunWriteReq(req *protos.WorkspaceAutomationRunWriteReq, hctx wsHelpers.HandlerContext) (*protos.WorkspaceAutomationRunWriteResp, error) {
	ctx := context.TODO()

	if err := wsHelpers.CheckStringField(&req.ScanId, "ScanId", 1, wsHelpers.IdFieldMaxLength); err != nil {
		return nil, err
	}
	if err := wsHelpers.CheckStringField(&req.Message, "Message", 0, wsHelpers.WorkspaceAutomationRunMessageMaxLength); err != nil {
		return nil, err
	}

	if _, err := getWorkspaceAutomation(ctx, req.AutomationId, hctx); err != nil {
		return nil, err
	}

	if _, err := wsHelpers.CheckObjectAccess(true, req.ScanId, protos.ObjectType_OT_SCAN, hctx); err != nil {
		return nil, err
	}

	coll := hctx.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationRunsName)
	runId := wsHelpers.MakeWorkspaceAutomationRunId(req.AutomationId, req.ScanId)
	now := uint32(hctx.Svcs.TimeStamper.GetTimeNowSec())

	existing := &protos.WorkspaceAutomationRun{}
	result := coll.FindOne(ctx, bson.M{"_id": runId})
	if result.Err() != nil {
		if result.Err() != mongo.ErrNoDocuments {
			return nil, result.Err()
		}
		existing = nil
	} else if err := result.Decode(existing); err != nil {
		return nil, err
	}

	run := &protos.WorkspaceAutomationRun{}

	switch req.Status {
	case protos.WorkspaceAutomationRun_RUNNING:
		if existing != nil && existing.Status == protos.WorkspaceAutomationRun_RUNNING && existing.RunUserId != hctx.SessUser.User.Id && now-existing.StartedUnixSec < workspaceAutomationRunStaleSec {
			wsHelpers.PrepareWorkspaceAutomationRunForClient(existing, hctx.Svcs)
			name := existing.RunUserId
			if existing.RunUser != nil {
				name = existing.RunUser.Name
			}
			startTime := time.Unix(int64(existing.StartedUnixSec), 0).UTC().Format(time.RFC3339)
			return nil, errorwithstatus.MakeBadRequestError(fmt.Errorf("This workspace is already being generated by %v (started %v)", name, startTime))
		}

		run = &protos.WorkspaceAutomationRun{
			Id:             runId,
			AutomationId:   req.AutomationId,
			ScanId:         req.ScanId,
			Status:         protos.WorkspaceAutomationRun_RUNNING,
			RunUserId:      hctx.SessUser.User.Id,
			StartedUnixSec: now,
		}

		// Files from the last run stay attached until this run replaces them
		if existing != nil {
			run.FileIds = existing.FileIds
		}

	case protos.WorkspaceAutomationRun_COMPLETE, protos.WorkspaceAutomationRun_ERROR:
		if existing == nil {
			return nil, errorwithstatus.MakeBadRequestError(errors.New("Run must be started before it can be completed"))
		}

		run = existing
		run.Status = req.Status
		run.WorkspaceId = req.WorkspaceId
		if req.Status == protos.WorkspaceAutomationRun_COMPLETE || len(req.FileIds) > 0 {
			run.FileIds = req.FileIds
		}
		run.Message = req.Message
		run.RunUserId = hctx.SessUser.User.Id
		run.CompletedUnixSec = now

		if len(run.WorkspaceId) > 0 {
			if err := shareWorkspaceLikeScan(ctx, run.WorkspaceId, run.ScanId, hctx); err != nil {
				return nil, err
			}
		}

	default:
		return nil, errorwithstatus.MakeBadRequestError(fmt.Errorf("Invalid status: %v", req.Status.String()))
	}

	if _, err := coll.ReplaceOne(ctx, bson.M{"_id": runId}, run, options.Replace().SetUpsert(true)); err != nil {
		return nil, err
	}

	wsHelpers.PrepareWorkspaceAutomationRunForClient(run, hctx.Svcs)
	return &protos.WorkspaceAutomationRunWriteResp{Run: run}, nil
}

func shareWorkspaceLikeScan(ctx context.Context, workspaceId string, scanId string, hctx wsHelpers.HandlerContext) error {
	workspaceOwner, err := wsHelpers.CheckObjectAccess(true, workspaceId, protos.ObjectType_OT_SCREEN_CONFIG, hctx)
	if err != nil {
		return err
	}

	scanOwner, err := wsHelpers.CheckObjectAccess(false, scanId, protos.ObjectType_OT_SCAN, hctx)
	if err != nil {
		return err
	}

	viewerUsers := map[string]bool{}
	viewerGroups := map[string]bool{}
	editorUsers := map[string]bool{}
	editorGroups := map[string]bool{}

	addAll := func(list *protos.UserGroupList, users map[string]bool, groups map[string]bool) {
		if list == nil {
			return
		}
		for _, id := range list.UserIds {
			users[id] = true
		}
		for _, id := range list.GroupIds {
			groups[id] = true
		}
	}

	addAll(workspaceOwner.Viewers, viewerUsers, viewerGroups)
	addAll(workspaceOwner.Editors, editorUsers, editorGroups)
	addAll(scanOwner.Viewers, viewerUsers, viewerGroups)
	addAll(scanOwner.Editors, editorUsers, editorGroups)

	for id := range editorUsers {
		delete(viewerUsers, id)
	}
	for id := range editorGroups {
		delete(viewerGroups, id)
	}

	update := bson.D{
		{Key: "viewers", Value: bson.D{
			{Key: "userids", Value: utils.GetMapKeys(viewerUsers)},
			{Key: "groupids", Value: utils.GetMapKeys(viewerGroups)},
		}},
		{Key: "editors", Value: bson.D{
			{Key: "userids", Value: utils.GetMapKeys(editorUsers)},
			{Key: "groupids", Value: utils.GetMapKeys(editorGroups)},
		}},
	}

	_, err = hctx.Svcs.MongoDB.Collection(dbCollections.OwnershipName).UpdateByID(ctx, workspaceId, bson.D{{Key: "$set", Value: update}})
	return err
}
