package policy

/* Path param shared by get, update and delete */
type PolicyIdParam struct {
	ID string `uri:"id" binding:"required,uuid"`
}

/*
Body for create and update (PUT replaces the whole policy).

Bools are plain (not required): `required` rejects false, and false is a valid value here.
When waiting is enabled, the wait limits must be set; when it isn't, they may stay 0.
*/
type CreatePolicyRequest struct {
	Name                string `json:"name" binding:"required,min=3,max=64" example:"pdf-parsing"` // Resource name the policy applies to; unique
	Description         string `json:"description" binding:"omitempty,max=255" example:"Parsing uploaded PDF files"`
	GlobalLimit         int    `json:"global_limit" binding:"required,min=1" minimum:"1" example:"30"`                               // Max concurrent permits for the resource across everyone
	DefaultProductLimit int    `json:"default_product_limit" binding:"required,min=1,ltefield=GlobalLimit" minimum:"1" example:"15"` // Max concurrent permits per product; at most global_limit
	DefaultTenantLimit  int    `json:"default_tenant_limit" binding:"required,min=1,ltefield=GlobalLimit" minimum:"1" example:"3"`   // Max concurrent permits per tenant of a product; at most global_limit
	PermitTTL           int64  `json:"permit_ttl" binding:"required,min=1" minimum:"1" example:"120"`                                // Seconds a permit lives before it expires
	AllowRenewal        bool   `json:"allow_renewal" example:"true"`                                                                 // Whether a holder may extend its permit
	MaxPermitTTL        int64  `json:"max_permit_ttl" binding:"required,gtefield=PermitTTL" example:"600"`                           // Seconds a permit may live in total, renewals included; at least permit_ttl
	WaitingEnabled      bool   `json:"waiting_enabled" example:"true"`                                                               // Whether requests may wait for a free slot
	MaxWaitDuration     int64  `json:"max_wait_duration" binding:"min=0,required_if=WaitingEnabled true" minimum:"0" example:"5000"` // Milliseconds a request may wait at most; required when waiting is enabled
	MaxWaiters          int    `json:"max_waiters" binding:"min=0,required_if=WaitingEnabled true" minimum:"0" example:"100"`        // Requests allowed to wait at once; required when waiting is enabled
}

type UpdatePolicyRequest CreatePolicyRequest

func (r CreatePolicyRequest) toModel() *Policy {
	return &Policy{
		Name:                r.Name,
		Description:         r.Description,
		GlobalLimit:         r.GlobalLimit,
		DefaultProductLimit: r.DefaultProductLimit,
		DefaultTenantLimit:  r.DefaultTenantLimit,
		PermitTTL:           r.PermitTTL,
		AllowRenewal:        r.AllowRenewal,
		MaxPermitTTL:        r.MaxPermitTTL,
		WaitingEnabled:      r.WaitingEnabled,
		MaxWaitDuration:     r.MaxWaitDuration,
		MaxWaiters:          r.MaxWaiters,
	}
}

func (r UpdatePolicyRequest) toModel() *Policy {
	return CreatePolicyRequest(r).toModel()
}
