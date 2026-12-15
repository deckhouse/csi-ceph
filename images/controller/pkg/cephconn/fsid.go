/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cephconn

import (
	"encoding/json"
	"errors"
	"fmt"
)

const fsidCommand = `{"prefix":"fsid","format":"json"}`

func parseFSID(out []byte) (string, error) {
	var answer struct {
		FSID string `json:"fsid"`
	}
	if err := json.Unmarshal(out, &answer); err != nil {
		return "", fmt.Errorf("unable to parse the answer of ceph fsid %q: %w", out, err)
	}
	if answer.FSID == "" {
		return "", errors.New("ceph fsid answered without an FSID")
	}
	return answer.FSID, nil
}
