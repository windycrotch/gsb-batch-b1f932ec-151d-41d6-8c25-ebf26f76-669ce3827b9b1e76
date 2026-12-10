package policy

import "time"

type Policy struct {
	ID                  string    `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()" format:"uuid" example:"3f6c2a9e-8b1d-4c7a-9e2f-5d4b3a2c1e0f"`
	Name                string    `json:"name" gorm:"type:varchar(255);not null;uniqueIndex:idx_policy_name" example:"pdf-parsing"` // Resource name the policy applies to; unique
	Description         string    `json:"description,omitempty" gorm:"type:text" example:"Parsing uploaded PDF files"`
	GlobalLimit         int       `json:"global_limit" gorm:"not null" example:"30"`                    // Max concurrent permits for the resource across everyone
	DefaultProductLimit int       `json:"default_product_limit" gorm:"not null" example:"15"`           // Max concurrent permits per product
	DefaultTenantLimit  int       `json:"default_tenant_limit" gorm:"not null" example:"3"`             // Max concurrent permits per tenant of a product
	PermitTTL           int64     `json:"permit_ttl" gorm:"not null" example:"120"`                     // Seconds a permit lives before it expires
	AllowRenewal        bool      `json:"allow_renewal" gorm:"not null;default:false" example:"true"`   // Whether a holder may extend its permit
	MaxPermitTTL        int64     `json:"max_permit_ttl" gorm:"not null" example:"600"`                 // Seconds a permit may live in total, renewals included
	WaitingEnabled      bool      `json:"waiting_enabled" gorm:"not null;default:false" example:"true"` // Whether requests may wait for a free slot
	MaxWaitDuration     int64     `json:"max_wait_duration" gorm:"not null;default:0" example:"5000"`   // Milliseconds a request may wait at most
	MaxWaiters          int       `json:"max_waiters" gorm:"not null;default:0" example:"100"`          // Requests allowed to wait at once
	CreatedAt           time.Time `json:"created_at" gorm:"not null;autoCreateTime"`
	UpdatedAt           time.Time `json:"updated_at" gorm:"not null;autoUpdateTime"`
}

func (Policy) TableName() string {
	return "policies"
}

/* permit_ttl and max_permit_ttl are stored in seconds, max_wait_duration in milliseconds */

func (p *Policy) PermitTTLDuration() time.Duration {
	return time.Duration(p.PermitTTL) * time.Second
}

func (p *Policy) MaxPermitTTLDuration() time.Duration {
	return time.Duration(p.MaxPermitTTL) * time.Second
}

func (p *Policy) MaxWaitDurationValue() time.Duration {
	return time.Duration(p.MaxWaitDuration) * time.Millisecond
}
