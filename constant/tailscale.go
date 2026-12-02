package constant

import "time"

type TailscaleStatus struct {
	State     string     `json:"state"`
	LoginName *string    `json:"loginName"`
	Tags      []string   `json:"tags"`
	Tailnet   *string    `json:"tailnet"`
	KeyExpiry *time.Time `json:"keyExpiry"`
	Expired   *bool      `json:"expired"`
}
