package wsHelpers

import (
	"path"

	"github.com/pixlise/core/v5/api/filepaths"
	"github.com/pixlise/core/v5/api/services"
	protos "github.com/pixlise/core/v5/generated-protos"
)

const WorkspaceAutomationNameMaxLength = 100
const WorkspaceAutomationDescriptionMaxLength = 2000
const WorkspaceAutomationRunMessageMaxLength = 10000

func GetWorkspaceAutomationTemplatePath(automationId string) string {
	return path.Join(filepaths.WorkspaceAutomationRoot, automationId, "template.pptx")
}

func MakeWorkspaceAutomationRunId(automationId string, scanId string) string {
	return automationId + "_" + scanId
}

func PrepareWorkspaceAutomationForClient(automation *protos.WorkspaceAutomation, svcs *services.APIServices) {
	if len(automation.CreatorUserId) > 0 {
		if user, err := getUserInfo(automation.CreatorUserId, svcs.MongoDB, svcs.TimeStamper); err == nil && user != nil {
			automation.Creator = &protos.UserInfo{Id: user.Id, Name: user.Name, IconURL: user.IconURL}
		}
	}
}

func PrepareWorkspaceAutomationRunForClient(run *protos.WorkspaceAutomationRun, svcs *services.APIServices) {
	if len(run.RunUserId) > 0 {
		if user, err := getUserInfo(run.RunUserId, svcs.MongoDB, svcs.TimeStamper); err == nil && user != nil {
			run.RunUser = &protos.UserInfo{Id: user.Id, Name: user.Name, IconURL: user.IconURL}
		}
	}
}
