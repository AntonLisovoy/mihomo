package constant

import (
	"context"
	"time"
)

type TailscaleStatus struct {
	ActiveOperationID *string    `json:"activeOperationId"`
	State             string     `json:"state"`
	LoginName         *string    `json:"loginName"`
	Tags              []string   `json:"tags"`
	Tailnet           *string    `json:"tailnet"`
	KeyExpiry         *time.Time `json:"keyExpiry"`
	Expired           *bool      `json:"expired"`
}

type TailscaleOperation struct {
	ID      string  `json:"id"`
	Phase   string  `json:"phase"`
	URL     *string `json:"url"`
	Message string  `json:"message,omitempty"`
}

const TailscaleDirBusyMessage = "Предыдущее подключение ещё использует этот каталог"

// TailscaleController is implemented only by outbounds with Tailscale support.
type TailscaleController interface {
	TailscaleStatus(context.Context) (TailscaleStatus, error)
	BeginTailscaleLogin() (TailscaleOperation, error)
	TailscaleOperation(string) (TailscaleOperation, bool)
	CancelTailscaleLogin()
	TailscaleStateDir() (path string, busy bool, err error)
}

// TailscaleControl returns the underlying instance for identity comparisons.
// Callers retain the owning proxy for as long as they use its controller.
func TailscaleControl(p ProxyAdapter) TailscaleController {
	if wrapper, ok := p.(interface{ TailscaleControl() TailscaleController }); ok {
		return wrapper.TailscaleControl()
	}
	controller, _ := p.(TailscaleController)
	return controller
}
