//go:build windows

package secure

import (
	"golang.org/x/sys/windows"

	"twitchdropsminergo/internal/i18n"
)

// fileAllAccessMask 对应 FILE_ALL_ACCESS。
const fileAllAccessMask windows.ACCESS_MASK = 0x1f01ff

func HardenFile(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return i18n.Error("secure.get_current_user_failed", "error", err)
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return i18n.Error("secure.create_admin_sid_failed", "error", err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return i18n.Error("secure.create_system_sid_failed", "error", err)
	}

	entries := []windows.EXPLICIT_ACCESS{
		allowACE(user.User.Sid, windows.TRUSTEE_IS_USER),
		allowACE(admins, windows.TRUSTEE_IS_GROUP),
		allowACE(system, windows.TRUSTEE_IS_USER),
	}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return i18n.Error("secure.create_acl_failed", "error", err)
	}

	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	); err != nil {
		return i18n.Error("secure.set_acl_failed", "error", err)
	}

	return nil
}

func allowACE(sid *windows.SID, trusteeType windows.TRUSTEE_TYPE) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: fileAllAccessMask,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  trusteeType,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}
