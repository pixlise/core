package endpoints

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/pixlise/core/v5/api/dbCollections"
	queryparams "github.com/pixlise/core/v5/api/endpoints/query-params"
	apiRouter "github.com/pixlise/core/v5/api/router"
	"github.com/pixlise/core/v5/api/ws/wsHelpers"
	"github.com/pixlise/core/v5/core/errorwithstatus"
	protos "github.com/pixlise/core/v5/generated-protos"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const WorkspaceAutomationIdentifier = "id"

const MaxWorkspaceAutomationTemplateSizeBytes = 500 * 1024 * 1024

func readWorkspaceAutomation(params apiRouter.ApiHandlerGenericParams, id string) (*protos.WorkspaceAutomation, error) {
	if err := wsHelpers.CheckStringField(&id, "id", 1, wsHelpers.IdFieldMaxLength); err != nil {
		return nil, err
	}

	result := params.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationsName).FindOne(params.Request.Context(), bson.M{"_id": id})
	if result.Err() != nil {
		if result.Err() == mongo.ErrNoDocuments {
			return nil, errorwithstatus.MakeNotFoundError(id)
		}
		return nil, result.Err()
	}

	automation := &protos.WorkspaceAutomation{}
	err := result.Decode(automation)
	return automation, err
}

func PutWorkspaceAutomationTemplate(params apiRouter.ApiHandlerGenericParams) error {
	ctx := params.Request.Context()

	if !params.UserInfo.Permissions["PIXLISE_ADMIN"] {
		return errorwithstatus.MakeUnauthorisedError(errors.New("PutWorkspaceAutomationTemplate not allowed"))
	}

	automation, err := readWorkspaceAutomation(params, params.PathParams[WorkspaceAutomationIdentifier])
	if err != nil {
		return err
	}

	fileName := strings.ReplaceAll(params.PathParams[queryparams.FileNameIdentifier], "\\", "/")
	fileName = strings.TrimSpace(path.Base(fileName))
	if fileName == "." || fileName == ".." || fileName == "/" {
		fileName = ""
	}
	if err := wsHelpers.CheckStringField(&fileName, "filename", 1, wsHelpers.ScanFileNameMaxLength); err != nil {
		return err
	}

	if params.Request.ContentLength > MaxWorkspaceAutomationTemplateSizeBytes {
		return errorwithstatus.MakeStatusError(http.StatusRequestEntityTooLarge, fmt.Errorf("Template is too large, maximum size is %v MB", MaxWorkspaceAutomationTemplateSizeBytes/1024/1024))
	}

	fs, bucket := wsHelpers.GetScanFileStore(params.Svcs)
	storagePath := wsHelpers.GetWorkspaceAutomationTemplatePath(automation.Id)

	body := &io.LimitedReader{R: params.Request.Body, N: MaxWorkspaceAutomationTemplateSizeBytes + 1}
	if err := fs.WriteObjectStream(bucket, storagePath, body); err != nil {
		return fmt.Errorf("Failed to store template \"%v\": %v", fileName, err)
	}

	_, sizeBytes, err := fs.ObjectExists(bucket, storagePath)
	if err == nil && (sizeBytes <= 0 || sizeBytes > MaxWorkspaceAutomationTemplateSizeBytes) {
		err = errorwithstatus.MakeBadRequestError(fmt.Errorf("Template \"%v\" is empty or too large", fileName))
	}

	if err == nil {
		_, err = params.Svcs.MongoDB.Collection(dbCollections.WorkspaceAutomationsName).UpdateByID(ctx, automation.Id, bson.D{{Key: "$set", Value: bson.D{
			{Key: "pptxtemplatename", Value: fileName},
			{Key: "modifiedunixsec", Value: uint32(params.Svcs.TimeStamper.GetTimeNowSec())},
		}}})
	}

	if err != nil {
		if delErr := fs.DeleteObject(bucket, storagePath); delErr != nil {
			params.Svcs.Log.Errorf("PutWorkspaceAutomationTemplate: Failed to clean up %v/%v: %v", bucket, storagePath, delErr)
		}
		return err
	}

	params.Svcs.Log.Infof("PutWorkspaceAutomationTemplate: Stored \"%v\" (%v bytes) for automation %v", fileName, sizeBytes, automation.Id)
	return nil
}

func GetWorkspaceAutomationTemplate(params apiRouter.ApiHandlerGenericParams) error {
	automation, err := readWorkspaceAutomation(params, params.PathParams[WorkspaceAutomationIdentifier])
	if err != nil {
		return err
	}

	if len(automation.PptxTemplateName) <= 0 {
		return errorwithstatus.MakeNotFoundError("template")
	}

	fs, bucket := wsHelpers.GetScanFileStore(params.Svcs)
	stream, err := fs.ReadObjectStream(bucket, wsHelpers.GetWorkspaceAutomationTemplatePath(automation.Id))
	if err != nil {
		if fs.IsNotFoundError(err) {
			return errorwithstatus.MakeNotFoundError(automation.PptxTemplateName)
		}
		return err
	}
	defer stream.Close()

	header := params.Writer.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%v", url.PathEscape(automation.PptxTemplateName)))
	header.Set("Cache-Control", "private, no-cache")
	header.Set("X-Content-Type-Options", "nosniff")

	if _, err := io.Copy(params.Writer, stream); err != nil {
		return fmt.Errorf("Error copying template \"%v\" to the http response: %v", automation.PptxTemplateName, err)
	}

	return nil
}
