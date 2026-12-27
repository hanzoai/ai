// Copyright 2025 Hanzo AI, Inc.. All Rights Reserved.
// Portions Copyright 2025 The OpenAgent Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package controllers

import (
	"encoding/json"

	"hanzo.ai/ai/object"
	"hanzo.ai/ai/util"
)

// GetGlobalScales
// @Title GetGlobalScales
// @Tag Scale API
// @Success 200 {array} object.Scale The Response object
// @router /get-global-scales [get]
func (c *ApiController) GetGlobalScales() {
	scales, err := object.GetGlobalScales()
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	c.ResponseOk(object.GetMaskedScales(scales, true))
}

// GetScales
// @Title GetScales
// @Tag Scale API
// @router /get-scales [get]
func (c *ApiController) GetScales() {
	limit := c.Input().Get("pageSize")
	page := c.Input().Get("p")
	field := c.Input().Get("field")
	value := c.Input().Get("value")
	sortField := c.Input().Get("sortField")
	sortOrder := c.Input().Get("sortOrder")

	caller, ok := c.RequireSignedInUser()
	if !ok {
		return
	}
	org, owner := caller.Owner, caller.Name
	if util.IsSuperAdmin(caller) {
		org, owner = "", ""
	}

	if limit == "" || page == "" {
		scales, err := object.GetScales(org, owner)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}
		c.ResponseOk(object.GetMaskedScales(scales, true))
	} else {
		limit := util.ParseInt(limit)
		count, err := object.GetScaleCount(org, owner, field, value)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}
		paginator := util.NewPaginator(c.PageAsked(), limit, count)
		scales, err := object.GetPaginationScales(org, owner, paginator.Offset(), limit, field, value, sortField, sortOrder)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}
		c.ResponseOk(scales, paginator.Nums())
	}
}

// GetScale
// @router /get-scale [get]
func (c *ApiController) GetScale() {
	id := c.Input().Get("id")
	s, err := object.GetScale(id)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	if s == nil {
		c.ResponseOk(nil)
		return
	}
	if !filed(c.GetSessionUser(), s.Organization, s.Owner) {
		c.ResponseForbidden(c.T("auth:Unauthorized operation"))
		return
	}
	c.ResponseOk(object.GetMaskedScale(s, true))
}

// GetPublicScales
// @Title GetPublicScales
// @Tag Scale API
// @Success 200 {array} object.Scale The Response object
// @router /get-public-scales [get]
func (c *ApiController) GetPublicScales() {
	if c.GetSessionUsername() == "" {
		c.ResponseUnauthorized(c.T("auth:Please sign in first"))
		return
	}
	scales, err := object.GetPublicScales()
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	c.ResponseOk(object.GetMaskedScales(scales, true))
}

// UpdateScale
// @router /update-scale [post]
func (c *ApiController) UpdateScale() {
	owner, signedIn := c.RequireSignedIn()
	if !signedIn {
		return
	}
	id := c.Input().Get("id")
	var s object.Scale
	err := json.Unmarshal(c.Body(), &s)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	// Whose row this is, not what the body said — the same answer this table's
	// listing uses.
	s.Owner = owner
	existing, err := object.GetScale(id)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	if existing == nil {
		c.ResponseError(c.T("general:The task does not exist"))
		return
	}
	if !c.IsAdmin() {
		s.State = existing.State
	} else if s.State == object.ScaleStateHidden {
		s.State = object.ScaleStateHidden
	} else {
		s.State = object.ScaleStatePublic
	}
	if !filed(c.GetSessionUser(), existing.Organization, existing.Owner) {
		c.ResponseForbidden(c.T("auth:Unauthorized operation"))
		return
	}
	s.Organization = existing.Organization
	success, err := object.UpdateScale(id, &s)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	c.ResponseOk(success)
}

// AddScale
// @router /add-scale [post]
func (c *ApiController) AddScale() {
	owner, signedIn := c.RequireSignedIn()
	if !signedIn {
		return
	}
	var s object.Scale
	err := json.Unmarshal(c.Body(), &s)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	// Whose row this is, not what the body said — the same answer this table's
	// listing uses.
	s.Owner = owner
	if !c.IsAdmin() {
		s.State = object.ScaleStatePublic
	} else if s.State == object.ScaleStateHidden {
		s.State = object.ScaleStateHidden
	} else {
		s.State = object.ScaleStatePublic
	}
	s.Organization = c.GetSessionUser().Owner
	success, err := object.AddScale(&s)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	c.ResponseOk(success)
}

// DeleteScale
// @router /delete-scale [post]
func (c *ApiController) DeleteScale() {
	owner, signedIn := c.RequireSignedIn()
	if !signedIn {
		return
	}
	var s object.Scale
	err := json.Unmarshal(c.Body(), &s)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	// Whose row this is, not what the body said — the same answer this table's
	// listing uses.
	s.Owner = owner
	existing, err := object.GetScale(s.GetId())
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	if existing == nil || !filed(c.GetSessionUser(), existing.Organization, existing.Owner) {
		c.ResponseError(c.T("general:The task does not exist"))
		return
	}
	success, err := object.DeleteScale(&s)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	c.ResponseOk(success)
}
