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

import "testing"

func TestParseFSID(t *testing.T) {
	for _, tt := range []struct {
		out     string
		want    string
		wantErr bool
	}{
		{out: `{"fsid":"2f6c5e0a-1b52-4a0f-9a8e-0d3c1c6f7b11"}`, want: "2f6c5e0a-1b52-4a0f-9a8e-0d3c1c6f7b11"},
		{out: `{"fsid":""}`, wantErr: true},
		{out: `{}`, wantErr: true},
		{out: `2f6c5e0a-1b52-4a0f-9a8e-0d3c1c6f7b11`, wantErr: true},
	} {
		got, err := parseFSID([]byte(tt.out))
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("parseFSID(%s) = %q, %v; want %q, error %t", tt.out, got, err, tt.want, tt.wantErr)
		}
	}
}
