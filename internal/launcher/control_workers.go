package launcher

// control_workers.go — the control API's workers.* and identity.workers.*: each
// is what the command of the same purpose does (workercmd.go, identitycmd.go).

import "github.com/xynolog/sdk/go/api"

func controlWorkersList(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.WorkersListParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	workers, ok := machineWorkerList(u)
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return api.WorkersListResult{Workers: workers}, nil
}

func controlWorkersAdd(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.WorkersAddParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	worker, ok := addWorker(u, string(p.Name), string(p.Inference), given(p.Model))
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return worker, nil
}

func controlWorkersRemove(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.WorkersRemoveParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	workers, ok := removeWorker(u, string(p.Name))
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return api.WorkersListResult{Workers: workers}, nil
}

func controlWorkersGive(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.WorkersGiveParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	worker, ok := switchWorker(u, string(p.Name), p.Target.Root, true)
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return worker, nil
}

func controlWorkersWithdraw(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.WorkersWithdrawParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	worker, ok := switchWorker(u, string(p.Name), p.Target.Root, false)
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return worker, nil
}

func controlIdentityWorkersList(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.IdentityWorkersListParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	target, ok := rootLocalStack(u, LoadStackSet(), p.Target.Root)
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	list, ok := listOtherWorkers(u, target.KBRoot, "")
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return list, nil
}

func controlIdentityWorkersGrant(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.IdentityWorkersGrantParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	target, ok := rootLocalStack(u, LoadStackSet(), p.Target.Root)
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	granted, _, ok := grantOtherWorker(u, target.KBRoot, "", string(p.Name), "the key given", []byte(p.Key))
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return granted, nil
}

func controlIdentityWorkersRevoke(req *controlRequest, u *UI) (any, *controlFailure) {
	var p api.IdentityWorkersRevokeParams
	if f := req.decode(&p); f != nil {
		return nil, f
	}
	target, ok := rootLocalStack(u, LoadStackSet(), p.Target.Root)
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	remain, _, ok := revokeOtherWorker(u, target.KBRoot, "", string(p.Name))
	if !ok {
		return nil, failed(u, api.ControlErrorCodeFailed)
	}
	return remain, nil
}
