// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
// Portions Copyright 2023 The OpenAgent Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"encoding/json"
	"net/http"
	"strings"

	"hanzo.ai/ai/object"
	"hanzo.ai/ai/util"
)

// GetRecords
// @Title GetRecords
// @Tag Record API
// @Description get all records
// @Param   pageSize     query    string  true        "The size of each page"
// @Param   p     query    string  true        "The number of the page"
// @Success 200 {object} object.Record The Response object
// @router /get-records [get]
func (c *ApiController) GetRecords() {
	owner, allowed := c.GetScopedOwner()
	if !allowed {
		return
	}
	limit := c.Input().Get("pageSize")
	page := c.Input().Get("p")
	field := c.Input().Get("field")
	value := c.Input().Get("value")
	sortField := c.Input().Get("sortField")
	sortOrder := c.Input().Get("sortOrder")

	if limit == "" || page == "" {
		records, err := object.GetRecords(owner)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}

		c.ResponseOk(records)
	} else {
		limit, err := util.ParseIntWithError(limit)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}

		count, err := object.GetRecordCount(owner, field, value)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}

		paginator := util.NewPaginator(c.PageAsked(), limit, count)
		records, err := object.GetPaginationRecords(owner, paginator.Offset(), limit, field, value, sortField, sortOrder)
		if err != nil {
			c.ResponseError(err.Error())
			return
		}

		c.ResponseOk(records, paginator.Nums())
	}
}

// GetRecord
// @Title GetRecord
// @Tag Record API
// @Description get record
// @Param   id     query    string  true        "The id ( owner/name ) of the record"
// @Success 200 {object} object.Record The Response object
// @router /get-record [get]
func (c *ApiController) GetRecord() {
	record, ok := c.recordFor(c.Input().Get("id"))
	if !ok {
		return
	}

	c.ResponseOk(record)
}

// recordFor is the stored record an id names, when the caller reaches it.
//
// The id names an owner, but a numeric one is looked up by row number and that half
// is discarded, so an id written by one tenant finds another tenant's row. The row
// is asked whose it is. The refusal is written here when ok is false.
func (c *ApiController) recordFor(id string) (*object.Record, bool) {
	caller, ok := c.RequireSignedInUser()
	if !ok {
		return nil, false
	}
	record, err := object.GetRecord(id, c.GetAcceptLanguage())
	if err != nil {
		c.ResponseError(err.Error())
		return nil, false
	}
	if record == nil || !reaches(caller, record.Owner) {
		c.ResponseError("the record does not exist")
		return nil, false
	}
	return record, true
}

// UpdateRecord
// @Title UpdateRecord
// @Tag Record API
// @Description update record
// @Param   id     query    string  true        "The id ( owner/name ) of the record"
// @Param   body    body   object.Record  true        "The details of the record"
// @Success 200 {object} controllers.Response The Response object
// @router /update-record [post]
func (c *ApiController) UpdateRecord() {
	id := c.Input().Get("id")
	filed, ok := c.recordFor(id)
	if !ok {
		return
	}

	var record object.Record
	err := json.Unmarshal(c.Body(), &record)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	// An audit row belongs to the organization that filed it, the one GetRecords
	// reads back — not to whichever the body names.
	record.Owner, record.Organization = filed.Owner, filed.Organization

	c.JSON(http.StatusOK, wrapActionResponse(object.UpdateRecord(id, &record, c.GetAcceptLanguage())))
}

// AddRecord
// @Title AddRecord
// @Tag Record API
// @Description add a record
// @Param   body    body   object.Record  true        "The details of the record"
// @Success 200 {object} controllers.Response The Response object
// @router /add-record [post]
func (c *ApiController) AddRecord() {
	owner, allowed := c.GetScopedOwner()
	if !allowed {
		return
	}
	var record object.Record
	err := json.Unmarshal(c.Body(), &record)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	// An audit row belongs to the organization that filed it, the one GetRecords
	// reads back — not to whichever the body names.
	record.Owner, record.Organization = owner, owner

	if record.ClientIp == "" {
		record.ClientIp = c.getClientIp()
	}
	if record.UserAgent == "" {
		record.UserAgent = c.getUserAgent()
	}
	if record.Count == 0 {
		record.Count = 1
	}

	c.JSON(http.StatusOK, wrapActionResponse2(object.AddRecord(&record, c.GetAcceptLanguage())))
}

// AddRecords
// @Title AddRecords
// @Tag Record API
// @Description add multiple records
// @Param   body    body   []object.Record  true        "The details of the records"
// @Param   sync    query  string           false       "Set to 'true' or '1' to enable synchronous processing"
// @Success 200 {object} controllers.Response The Response object
// @router /add-records [post]
func (c *ApiController) AddRecords() {
	// Determine synchronous processing
	var syncEnabled bool
	syncParam := strings.ToLower(c.Input().Get("sync"))
	if syncParam == "true" || syncParam == "1" {
		syncEnabled = true
	} else {
		syncEnabled = false
	}
	owner, allowed := c.GetScopedOwner()
	if !allowed {
		return
	}
	var records []*object.Record
	err := json.Unmarshal(c.Body(), &records)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	// Every row in the batch belongs to the organization that filed it, the same as
	// one filed on its own.
	for _, record := range records {
		if record != nil {
			record.Owner, record.Organization = owner, owner
		}
	}

	if len(records) == 0 {
		c.ResponseError(c.T("controllers:No records to add"))
		return
	}

	clientIp := c.getClientIp()
	userAgent := c.getUserAgent()

	for i := range records {
		if records[i].ClientIp == "" {
			records[i].ClientIp = clientIp
		}
		if records[i].UserAgent == "" {
			records[i].UserAgent = userAgent
		}
		if records[i].Count == 0 {
			records[i].Count = 1
		}
	}

	c.JSON(http.StatusOK, wrapActionResponse2(object.AddRecords(records, syncEnabled, c.GetAcceptLanguage())))
}

// DeleteRecord
// @Title DeleteRecord
// @Tag Record API
// @Description delete a record
// @Param   body    body   object.Record  true        "The details of the record"
// @Success 200 {object} controllers.Response The Response object
// @router /delete-record [post]
func (c *ApiController) DeleteRecord() {
	var record object.Record
	err := json.Unmarshal(c.Body(), &record)
	if err != nil {
		c.ResponseError(err.Error())
		return
	}
	filed, ok := c.recordFor(record.UniqueId())
	if !ok {
		return
	}

	c.JSON(http.StatusOK, wrapActionResponse(object.DeleteRecord(filed)))
}
