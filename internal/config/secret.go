// Copyright 2026 The Casdoor Authors. All Rights Reserved.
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

package config

import "strings"

// secretPrefix marks values protected by the platform secret store (DPAPI on
// Windows). Values without the prefix are plaintext and are kept as-is.
const secretPrefix = "casdoor-secret:"

// IsEncrypted reports whether the value was produced by protectSecret.
func IsEncrypted(value string) bool {
	return strings.HasPrefix(value, secretPrefix)
}
