package verbs

// mcp_jobs.go — a delegated job, as `xynolog mcp` answers it. A delegating
// tool (mark_delegate, yield_generate) waits for its job, sending its
// progress as notifications when the client asked for them, and cancels the
// job when the call is cancelled. job_status reads one later; jobAnswer is
// how a job's status becomes an answer, the one mapping that job_status and,
// once the MCP library carries the Tasks extension, tasks/get both give
// (LAUNCHER-MCP §Delegated jobs as MCP Tasks).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xynolog/cli/internal/launcher"
	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

// jobCancelWithin is how long a cancelled call waits for the queue to take
// its job's cancellation.
const jobCancelWithin = 10 * time.Second

// followDelegation follows job until it completes, and gives its completion.
// A job that fails, or one whose call is cancelled, is the tool's error; a
// cancelled call cancels its job, which the queue does cooperatively: a
// running job stops when its worker does.
func followDelegation[C api.JobCompleteCommandMember](ctx context.Context, call mcpCall, job *xynolog.Delegation[C]) (C, error) {
	var done C
	c := call.client()
	following, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(c.Context(), stop)()
	notify := progressNotifier(ctx, call)
	var jobID api.JobId
	for event, err := range job.Events(following) {
		if err != nil {
			var failed *xynolog.JobError
			switch {
			case ctx.Err() != nil && !jobID.IsZero():
				return done, cancelJob(ctx, c, jobID)
			case errors.As(err, &failed):
				return done, &mcpRefusal{fmt.Sprintf("Job %s failed: %s", failed.JobID, failed.Message)}
			}
			return done, err
		}
		switch e := event.(type) {
		case api.JobEventCreated[C]:
			jobID = e.Data.JobId
			notify(fmt.Sprintf("Job %s created", jobID))
		case api.JobEventProgress[C]:
			if text := progressText(e.Data.Message); text != "" {
				notify(text)
			}
		case api.JobEventFailed[C]:
			notify(fmt.Sprintf("An attempt failed (%s); the queue is running the job again", e.Data.Error))
		case api.JobEventComplete[C]:
			return e.Data, nil
		}
	}
	// Events ends with neither an event nor a failure once the call is
	// cancelled.
	if ctx.Err() != nil && !jobID.IsZero() {
		return done, cancelJob(ctx, c, jobID)
	}
	return done, fmt.Errorf("job %s was no longer followed before it completed", jobID)
}

// cancelJob cancels the job of a call that was cancelled, and says so as the
// call's error.
func cancelJob(ctx context.Context, c *launcher.VerbClient, jobID api.JobId) error {
	asked, cancelled := context.WithTimeout(context.WithoutCancel(ctx), jobCancelWithin)
	defer cancelled()
	if _, err := c.Job.Cancel(asked, jobID); err != nil {
		return &mcpRefusal{fmt.Sprintf("The call was cancelled; cancelling its job %s failed: %v", jobID, err)}
	}
	return &mcpRefusal{fmt.Sprintf("The call was cancelled, and so was its job %s.", jobID)}
}

// progressNotifier sends a call's progress as notifications, when the
// client gave the call a progress token, and does nothing otherwise; ctx is
// the call's, which ties each notification to its request. Each
// notification is one step further on: a job states no total.
func progressNotifier(ctx context.Context, call mcpCall) func(said string) {
	token := call.request.Params.GetProgressToken()
	if token == nil {
		return func(string) {}
	}
	steps := 0.0
	return func(said string) {
		steps++
		err := call.request.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Message: said, Progress: steps})
		if err != nil {
			fmt.Fprintf(os.Stderr, "xynolog mcp: a progress notification was not sent: %v\n", err)
		}
	}
}

// callersJob is the job jobID as the queue holds it, one of api.Job's
// members, when the person signed in to the call's knowledge base asked for
// it. A job that is another person's, or that the queue no longer keeps, is
// unknown: a server answering a job id it was not given reveals nothing
// about it.
func callersJob(ctx context.Context, call mcpCall, jobID api.JobId) (any, error) {
	job, err := call.client().Job.Status(ctx, jobID)
	var failed *xynolog.BusRequestError
	if errors.As(err, &failed) && failed.Code == api.BusRequestErrorCodeNotFound {
		return nil, unknownJob(jobID)
	}
	if err != nil {
		return nil, err
	}
	held, err := job.Member()
	if err != nil {
		return nil, unknownState(jobID, err)
	}
	asker, err := askerOf(jobID, held)
	if err != nil {
		return nil, err
	}
	signee, err := call.session.Signee(ctx)
	if err != nil {
		return nil, err
	}
	if signee.Did != asker {
		return nil, unknownJob(jobID)
	}
	return held, nil
}

// askerOf is who asked for a job, whichever of api.Job's members it is.
func askerOf(jobID api.JobId, held any) (api.UserId, error) {
	switch job := held.(type) {
	case api.JobPending:
		return job.Metadata.UserId, nil
	case api.JobRunning:
		return job.Metadata.UserId, nil
	case api.JobComplete:
		return job.Metadata.UserId, nil
	case api.JobFailed:
		return job.Metadata.UserId, nil
	case api.JobCancelled:
		return job.Metadata.UserId, nil
	}
	return api.UserId{}, unknownState(jobID, fmt.Errorf("%T", held))
}

func unknownState(jobID api.JobId, err error) error {
	return fmt.Errorf("job %s is in a state this launcher does not know: %w", jobID, err)
}

func unknownJob(jobID api.JobId) error {
	return &mcpRefusal{fmt.Sprintf("No job %s is known to this knowledge base.", jobID)}
}

// jobAnswer is a job, one of api.Job's members, as a tool answers it:
// working, with its last progress; completed, with its result; or cancelled.
// A job that failed is the tool's error, with the worker's words: a job's
// failure is the tool's, not the protocol's.
func jobAnswer(jobID api.JobId, held any) (mcpAnswer, error) {
	answer := map[string]any{"jobId": jobID}
	switch job := held.(type) {
	case api.JobPending:
		answer["status"] = "working"
	case api.JobRunning:
		answer["status"] = "working"
		reported, err := job.Progress.Member()
		if err != nil {
			return mcpAnswer{}, fmt.Errorf("job %s's progress cannot be read: %w", jobID, err)
		}
		// Before its first report a job's progress is an empty object.
		if progress, ok := reported.(api.JobProgress); ok {
			if said := progressText(progress.Message); said != "" {
				answer["statusMessage"] = said
			}
		}
	case api.JobComplete:
		answer["status"] = "completed"
		answer["result"] = job.Result
	case api.JobCancelled:
		answer["status"] = "cancelled"
	case api.JobFailed:
		return mcpAnswer{}, &mcpRefusal{fmt.Sprintf("Job %s failed: %s", jobID, job.Error)}
	default:
		return mcpAnswer{}, unknownState(jobID, fmt.Errorf("%T", held))
	}
	return mcpAnswer{structured: answer}, nil
}
