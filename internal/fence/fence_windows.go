package fence

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// lowToken is this process's token at the low integrity level. Windows
// refuses its writes and deletes on everything not labelled low itself.
var lowToken = sync.OnceValues(func() (windows.Token, error) {
	var own, low windows.Token
	const access = windows.TOKEN_DUPLICATE | windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT | windows.TOKEN_ASSIGN_PRIMARY
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &own); err != nil {
		return 0, err
	}
	defer own.Close()
	if err := windows.DuplicateTokenEx(own, access, nil, windows.SecurityImpersonation, windows.TokenPrimary, &low); err != nil {
		return 0, err
	}
	sid, err := windows.CreateWellKnownSid(windows.WinLowLabelSid)
	if err != nil {
		return 0, err
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: sid, Attributes: windows.SE_GROUP_INTEGRITY}}
	return low, windows.SetTokenInformation(low, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size())
})

const lowLabel = "S:(ML;OICI;NW;;;LW)"

// label lets low-integrity processes write in dir and everything below it.
func label(dir string) error {
	have, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if have.String() == lowLabel {
		return nil
	}
	want, err := windows.SecurityDescriptorFromString(lowLabel)
	if err != nil {
		return err
	}
	sacl, _, err := want.SACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION, nil, nil, nil, sacl)
}

func apply(cmd *exec.Cmd, roots []string) error {
	token, err := lowToken()
	if err != nil {
		return err
	}
	for _, root := range roots {
		if err := label(root); err != nil {
			return err
		}
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Token = syscall.Token(token)
	// The app's own console belongs to a higher level, so the command gets one.
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	return nil
}
