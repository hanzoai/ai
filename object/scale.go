// Copyright 2025 Hanzo AI, Inc.. All Rights Reserved.
// Portions Copyright 2025 The OpenAgent Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package object

import (
	"fmt"

	"hanzo.ai/ai/util"
	"hanzo.ai/dbx"
)

// Scale state values for visibility (which scales are included in public lists).
const (
	ScaleStatePublic = "Public"
	ScaleStateHidden = "Hidden"
)

// Scale is a reusable rubric / evaluation scale (量表), referenced by tasks via Task.Scale (owner/name id).
type Scale struct {
	Owner        string `db:"pk" json:"owner"`
	Name         string `db:"pk" json:"name"`
	Organization string `json:"organization" default:"''"`
	CreatedTime  string `json:"createdTime"`
	DisplayName  string `json:"displayName"`
	Text         string `json:"text"`
	State        string `json:"state"`
}

func GetMaskedScale(scale *Scale, isMaskEnabled bool) *Scale {
	if !isMaskEnabled {
		return scale
	}
	if scale == nil {
		return nil
	}
	return scale
}

func GetMaskedScales(scales []*Scale, isMaskEnabled bool) []*Scale {
	if !isMaskEnabled {
		return scales
	}
	for _, s := range scales {
		s = GetMaskedScale(s, isMaskEnabled)
	}
	return scales
}

func GetGlobalScales() ([]*Scale, error) {
	return allRows[Scale]("scale")
}

func GetScales(org, owner string) ([]*Scale, error) {
	return filedRows[Scale]("scale", org, owner)
}

// shared reports whether a scale is one the platform offers everybody: the platform
// admin's own. A person named admin in another organization shares nothing.
func (s *Scale) shared() bool {
	return s.Owner == "admin" && (s.Organization == "admin" || s.Organization == "")
}

// serves reports whether a task may be marked against a scale: a shared one, or one
// the same person filed.
func (s *Scale) serves(task *Task) bool {
	return s.shared() || (s.Owner == task.Owner && s.Organization == task.Organization)
}

// GetPublicScales returns the shared scales that are not hidden.
func GetPublicScales() ([]*Scale, error) {
	scales := []*Scale{}
	err := adapter.db.Select().From("scale").Where(dbx.NewExp("owner = 'admin' AND organization IN ('admin', '') AND (state = {:p0} OR state = '' OR state IS NULL)", dbx.Params{"p0": ScaleStatePublic})).OrderBy("created_time DESC").All(&scales)
	if err != nil {
		return scales, err
	}
	return scales, nil
}

func getScale(owner string, name string) (*Scale, error) {
	s := Scale{Owner: owner, Name: name}
	existed, err := getOne(adapter.db, "scale", &s, pk2(s.Owner, s.Name))
	if err != nil {
		return &s, err
	}
	if existed {
		return &s, nil
	}
	return nil, nil
}

func GetScale(id string) (*Scale, error) {
	owner, name, err := util.GetOwnerAndNameFromIdWithError(id)
	if err != nil {
		return nil, err
	}
	return getScale(owner, name)
}

func UpdateScale(id string, scale *Scale) (bool, error) {
	owner, name, err := util.GetOwnerAndNameFromIdWithError(id)
	if err != nil {
		return false, err
	}
	_, err = getScale(owner, name)
	if err != nil {
		return false, err
	}
	if scale == nil {
		return false, nil
	}
	scale.Owner = owner
	scale.Name = name
	err = adapter.db.Model(scale).Update()
	if err != nil {
		return false, err
	}
	return true, nil
}

func AddScale(scale *Scale) (bool, error) {
	return addRow(scale)
}

func DeleteScale(scale *Scale) (bool, error) {
	return deleteRow("scale", scale.Owner, scale.Name)
}

func (s *Scale) GetId() string {
	return fmt.Sprintf("%s/%s", s.Owner, s.Name)
}

func GetScaleCount(org, owner, field, value string) (int64, error) {
	return queryCount(filedQuery(org, owner, -1, -1, field, value, "", ""), "scale")
}

func GetPaginationScales(org, owner string, offset, limit int, field, value, sortField, sortOrder string) ([]*Scale, error) {
	scales := []*Scale{}
	err := queryFind(filedQuery(org, owner, offset, limit, field, value, sortField, sortOrder), "scale", &scales)
	return scales, err
}
