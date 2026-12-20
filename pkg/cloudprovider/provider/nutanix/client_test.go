/*
Copyright 2026 The Machine Controller Authors.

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

package nutanix

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
)

// fakePrismCentral accepts only the session it handed out last.
type fakePrismCentral struct {
	lock    sync.Mutex
	logins  int
	session string
	// bodies are the request bodies of all calls to vms/list, including rejected ones.
	bodies []string
}

func (f *fakePrismCentral) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.lock.Lock()
	defer f.lock.Unlock()

	switch r.URL.Path {
	case "/api/nutanix/v3/users/me":
		f.logins++
		f.session = fmt.Sprintf("session-%d", f.logins)
		http.SetCookie(w, &http.Cookie{Name: "NTNX_IGW_SESSION", Value: f.session})
		fmt.Fprint(w, `{}`)

	case "/api/nutanix/v3/vms/list":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.bodies = append(f.bodies, string(body))

		cookie, err := r.Cookie("NTNX_IGW_SESSION")
		if err != nil || cookie.Value != f.session {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"metadata": {"total_matches": 1}, "entities": [{"status": {"name": "my-vm"}}]}`)

	default:
		http.NotFound(w, r)
	}
}

func (f *fakePrismCentral) invalidateSession() {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.session = "invalidated"
}

func TestRequestIsResentAfterSessionExpired(t *testing.T) {
	prism := &fakePrismCentral{}
	server := httptest.NewUnstartedServer(prism)
	// On a reused connection net/http can rewind the body itself and hide a missing
	// reset in the client, so make every request use a new connection.
	server.Config.SetKeepAlivesEnabled(false)
	server.StartTLS()
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse server URL: %v", err)
	}
	port, err := strconv.Atoi(serverURL.Port())
	if err != nil {
		t.Fatalf("failed to parse server port: %v", err)
	}

	client, err := GetClientSet(&Config{
		Endpoint:      serverURL.Hostname(),
		Port:          &port,
		Username:      "user",
		Password:      "password",
		AllowInsecure: true,
		ClusterName:   t.Name(),
	})
	if err != nil {
		t.Fatalf("failed to get client: %v", err)
	}

	prism.invalidateSession()

	vm, err := getVMByName(context.Background(), client, "my-vm", nil)
	if err != nil {
		t.Fatalf("failed to get VM after the session expired: %v", err)
	}
	if *vm.Status.Name != "my-vm" {
		t.Errorf("expected VM %q, got %q", "my-vm", *vm.Status.Name)
	}

	prism.lock.Lock()
	defer prism.lock.Unlock()

	if prism.logins != 2 {
		t.Errorf("expected 2 logins, got %d", prism.logins)
	}
	if len(prism.bodies) != 2 {
		t.Fatalf("expected the request to be sent twice, got %d", len(prism.bodies))
	}
	if prism.bodies[0] == "" || prism.bodies[1] != prism.bodies[0] {
		t.Errorf("expected the retry to send the same body again, got %q and then %q", prism.bodies[0], prism.bodies[1])
	}
}
