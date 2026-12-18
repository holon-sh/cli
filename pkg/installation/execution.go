package installation

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/holon-sh/protocol"
	"k8s.io/apimachinery/pkg/util/sets"
)

func replaceExecution(ctx context.Context, manager *Client, name string,
	baseline protocol.SessionResponse, desired protocol.AppsRequest, remove ...string,
) (protocol.SessionResponse, error) {
	current := baseline
	desired.RequestID = cmp.Or(desired.RequestID, strings.ToLower(rand.Text()))
	for range 3 {
		token, err := manager.controlToken(ctx)
		if err != nil {
			return protocol.SessionResponse{}, err
		}
		input := protocol.UpdateSessionRequest{
			SessionRequest:    protocol.SessionRequest{Session: name},
			WritePrecondition: protocol.WritePrecondition{ExpectedRevision: current.Revision, CreateOnly: current.Revision == ""}, Desired: desired,
			Remove: remove,
		}
		var accepted protocol.SessionResponse
		err = manager.client.Call(ctx, ControlPlane(name), token, protocol.ToolUpdateSession, input, &accepted)
		if err == nil {
			return retryOperation(ctx, manager, accepted)
		}
		status := HTTPStatus(err)
		precondition := status == http.StatusPreconditionFailed
		if status == http.StatusConflict {
			return protocol.SessionResponse{}, anotherDeploy(baseline, current, err)
		}
		if status != 0 && !precondition && status < 500 {
			return protocol.SessionResponse{}, err
		}
		latest, readErr := manager.Session(ctx, name)
		if readErr != nil {
			return protocol.SessionResponse{}, errors.Join(err, readErr)
		}
		if current.UID != "" && latest.UID != current.UID {
			return protocol.SessionResponse{}, errors.New("execution identity changed")
		}
		names := make(sets.Set[string], max(len(remove), len(desired.Apps)))
		names.Insert(remove...)
		for _, app := range desired.Apps {
			names.Insert(app.Name)
		}
		latestNamed := namedApps(latest.Apps, names)
		if len(protocol.ChangedApps(latestNamed, desired.Apps)) == 0 {
			return retryOperation(ctx, manager, latest)
		}
		if !precondition {
			return protocol.SessionResponse{}, errors.New("replacement outcome conflicts with current desired state")
		}
		if baseline.Revision == "" {
			return protocol.SessionResponse{}, errors.New("execution was created concurrently")
		}
		if concurrent := protocol.ChangedApps(namedApps(baseline.Apps, names), latestNamed); len(concurrent) != 0 {
			return protocol.SessionResponse{}, errors.New("another deploy changed " + strings.Join(concurrent, ", ") + " while this one was in progress")
		}
		current = latest
	}
	return protocol.SessionResponse{}, anotherDeploy(baseline, current, errors.New("execution kept changing after three write attempts"))
}

func anotherDeploy(baseline, current protocol.SessionResponse, err error) error {
	if changed := protocol.ChangedApps(baseline.Apps, current.Apps); len(changed) != 0 {
		return fmt.Errorf("another deploy changed %s while this one was in progress: %w", strings.Join(changed, ", "), err)
	}
	return err
}

func namedApps(apps []protocol.App, names sets.Set[string]) []protocol.App {
	selected := make([]protocol.App, 0, min(len(apps), len(names)))
	for _, app := range apps {
		if names.Has(app.Name) {
			selected = append(selected, app)
		}
	}
	return selected
}
