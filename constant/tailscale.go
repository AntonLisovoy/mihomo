package constant

import "time"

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
