package installation

import (
	"time"

	"github.com/holon-sh/protocol"
)

type (
	// sessionAnswer is a session's answer with what the installation worked out about its apps when it was read, which
	// protocol.SessionResponse does not carry yet. An older installation sends no compute.
	sessionAnswer struct {
		protocol.SessionResponse

		Compute sessionCompute `json:"compute"`
	}
	sessionCompute struct {
		Apps []appCompute `json:"apps"`
	}
	appCompute struct {
		App     string   `json:"app"`
		Session string   `json:"session"`
		Notices []notice `json:"notices"`
	}
	// notice is one thing that happened to an app, in the installation's own sentence.
	notice struct {
		Reason  string    `json:"reason"`
		LastAt  time.Time `json:"lastAt"`
		Message string    `json:"message"`
	}
)
