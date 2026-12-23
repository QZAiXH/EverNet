package bootstrap

import (
	"testing"

	"github.com/egoist/mygo"
)

func TestDesktopMicrophonePermission(t *testing.T) {
	const trusted = "mygo://localhost"
	for _, tc := range []struct {
		origin      string
		permissions []mygo.Permission
		allow       bool
	}{
		{trusted, []mygo.Permission{mygo.PermissionMicrophone}, true},
		{trusted, nil, false},
		{trusted, []mygo.Permission{mygo.PermissionCamera}, false},
		{trusted, []mygo.Permission{mygo.PermissionMicrophone, mygo.PermissionCamera}, false},
		{"mygo://localhost.example", []mygo.Permission{mygo.PermissionMicrophone}, false},
		{"https://localhost", []mygo.Permission{mygo.PermissionMicrophone}, false},
		{"", []mygo.Permission{mygo.PermissionMicrophone}, false},
	} {
		if DesktopPermission(mygo.PermissionRequest{Origin: tc.origin, Permissions: tc.permissions}) != tc.allow {
			t.Errorf("permission %s %v", tc.origin, tc.permissions)
		}
	}
}
