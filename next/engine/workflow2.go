package engine

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// Workflows v2 (workflow2.*): stubs until the engine side lands, so the API and the web's fixtures can wire them.

var errWorkflow2Unbuilt = &contract.Error{Code: contract.ErrInvalid, Message: "workflows v2 is not built yet"}

func (s *Service) Workflow2Run(ctx context.Context, caller contract.Principal, req contract.Workflow2RunRequest) (contract.Workflow2RunResponse, *contract.Error) {
	return contract.Workflow2RunResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Send(ctx context.Context, caller contract.Principal, req contract.Workflow2SendRequest) (contract.Workflow2SendResponse, *contract.Error) {
	return contract.Workflow2SendResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Steer(ctx context.Context, caller contract.Principal, req contract.Workflow2SteerRequest) (contract.Workflow2SteerResponse, *contract.Error) {
	return contract.Workflow2SteerResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Stop(ctx context.Context, caller contract.Principal, req contract.Workflow2StopRequest) (contract.Workflow2StopResponse, *contract.Error) {
	return contract.Workflow2StopResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2List(ctx context.Context, caller contract.Principal, req contract.Workflow2ListRequest) (contract.Workflow2ListResponse, *contract.Error) {
	return contract.Workflow2ListResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Status(ctx context.Context, caller contract.Principal, req contract.Workflow2StatusRequest) (contract.Workflow2StatusResponse, *contract.Error) {
	return contract.Workflow2StatusResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Node(ctx context.Context, caller contract.Principal, req contract.Workflow2NodeRequest) (contract.Workflow2NodeResponse, *contract.Error) {
	return contract.Workflow2NodeResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2NodeStart(ctx context.Context, caller contract.Principal, req contract.Workflow2NodeStartRequest) (contract.Workflow2NodeStartResponse, *contract.Error) {
	return contract.Workflow2NodeStartResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2NodeEnd(ctx context.Context, caller contract.Principal, req contract.Workflow2NodeEndRequest) (contract.Workflow2NodeEndResponse, *contract.Error) {
	return contract.Workflow2NodeEndResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Take(ctx context.Context, caller contract.Principal, req contract.Workflow2TakeRequest) (contract.Workflow2TakeResponse, *contract.Error) {
	return contract.Workflow2TakeResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2ItemEnd(ctx context.Context, caller contract.Principal, req contract.Workflow2ItemEndRequest) (contract.Workflow2ItemEndResponse, *contract.Error) {
	return contract.Workflow2ItemEndResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Post(ctx context.Context, caller contract.Principal, req contract.Workflow2PostRequest) (contract.Workflow2PostResponse, *contract.Error) {
	return contract.Workflow2PostResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2StatusLine(ctx context.Context, caller contract.Principal, req contract.Workflow2StatusLineRequest) (contract.Workflow2StatusLineResponse, *contract.Error) {
	return contract.Workflow2StatusLineResponse{}, errWorkflow2Unbuilt
}

func (s *Service) Workflow2Ended(ctx context.Context, caller contract.Principal, req contract.Workflow2EndedRequest) (contract.Workflow2EndedResponse, *contract.Error) {
	return contract.Workflow2EndedResponse{}, errWorkflow2Unbuilt
}
