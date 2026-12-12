package workspacepath

import (
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func Canonical(path string) (string, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(
		pathPtr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	fileType, err := windows.GetFileType(handle)
	if err != nil {
		return "", err
	}
	if fileType != windows.FILE_TYPE_DISK {
		return "", syscall.EINVAL
	}
	buffer := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], uint32(len(buffer)), 0)
	if err != nil {
		return "", err
	}
	if n >= uint32(len(buffer)) {
		return "", syscall.ENAMETOOLONG
	}
	resolved := windows.UTF16ToString(buffer[:n])
	if strings.HasPrefix(resolved, `\\?\UNC\`) {
		return `\\` + strings.TrimPrefix(resolved, `\\?\UNC\`), nil
	}
	return strings.TrimPrefix(resolved, `\\?\`), nil
}

// LinkCount is 1 on Windows, where FileInfo does not report hard links.
func LinkCount(os.FileInfo) uint64 { return 1 }

// FileLinkCount queries the open handle because Windows FileInfo omits the
// number of hard links. Use this before reading file contents.
func FileLinkCount(file *os.File) (uint64, error) {
	var information windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &information); err != nil {
		return 0, err
	}
	return uint64(information.NumberOfLinks), nil
}

func IsLink(info os.FileInfo) bool {
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	}
	return info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
}
