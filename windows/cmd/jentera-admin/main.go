//go:build windows

// jentera-admin menjalankan satu command sebagai Administrator, setelah orang di depan PC
// menyetujuinya di popup UAC. Outputnya kembali ke terminal yang memanggil.
//
//	jentera-admin choco install godot -y
//
// Yang diminta naik hak adalah cmd.exe milik Windows, bukan program ini. Dengan begitu,
// "Tampilkan detail" di popup UAC memperlihatkan command lengkapnya, dan program di folder
// yang bisa diubah AI tidak pernah berjalan sebagai Administrator.
package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const exitDenied = 126

func main() {
	command := tail(windows.UTF16PtrToString(windows.GetCommandLine()))
	if command == "" || strings.ContainsAny(command, "\r\n") {
		fmt.Fprintln(os.Stderr, "Pemakaian: jentera-admin COMMAND [ARGUMEN...]\n"+
			"Command dijalankan cmd.exe dari folder System32, jadi tulis path lengkap dan satu baris saja.\n"+
			`Untuk PowerShell: jentera-admin powershell -Command "..."`)
		os.Exit(64)
	}
	code, err := run(command)
	if errors.Is(err, windows.ERROR_CANCELLED) {
		fmt.Fprintln(os.Stderr, "Ditolak di PC, atau popup UAC tidak dijawab.")
		os.Exit(exitDenied)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "jentera-admin:", err)
		os.Exit(1)
	}
	os.Exit(int(code))
}

// tail mengambil semua teks setelah nama program apa adanya. os.Args tidak dipakai, karena
// tanda kutip aslinya sudah hilang di sana.
func tail(line string) string {
	end := strings.IndexAny(line, " \t")
	if strings.HasPrefix(line, `"`) {
		end = strings.Index(line[1:], `"`)
		if end >= 0 {
			end += 2
		}
	}
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(line[end:])
}

// arguments menyusun argumen cmd.exe. Tanda kurung membuat output semua bagian command
// masuk ke pipe, termasuk yang disambung dengan &.
func arguments(command, pipe string) string {
	return `/d /s /c "chcp 65001 >nul & (` + command + `) >` + pipe + ` 2>&1"`
}

func run(command string) (code uint32, err error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return 0, err
	}
	name := `\\.\pipe\jentera-admin-` + rand.Text()
	pipe, err := windows.CreateNamedPipe(windows.StringToUTF16Ptr(name),
		windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 64<<10, 0, nil)
	if err != nil {
		return 0, err
	}
	fmt.Fprintln(os.Stderr, "Menunggu persetujuan UAC di PC ini. Kalau popup-nya tidak terlihat, buka ikon perisai di taskbar.")
	process, err := elevate(filepath.Join(system, "cmd.exe"), arguments(command, name), system)
	if err != nil {
		return 0, err
	}

	var connected atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := windows.ConnectNamedPipe(pipe, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			return
		}
		connected.Store(true)
		p := make([]byte, 32<<10)
		for {
			var n uint32
			if err := windows.ReadFile(pipe, p, &n, nil); err != nil {
				return
			}
			_, _ = os.Stdout.Write(p[:n])
		}
	}()
	if _, err := windows.WaitForSingleObject(process, windows.INFINITE); err != nil {
		return 0, err
	}
	// Proses yang ditinggalkan command bisa menahan pipe, jadi jangan menunggu terus.
	// Pipe tidak pernah tersambung kalau cmd.exe menolak command-nya.
	wait := 200 * time.Millisecond
	if connected.Load() {
		wait = 2 * time.Second
	}
	select {
	case <-done:
	case <-time.After(wait):
	}
	if !connected.Load() {
		fmt.Fprintln(os.Stderr, "cmd.exe tidak bisa membaca command itu. Tanda kurung harus berada di dalam tanda kutip.")
	}
	err = windows.GetExitCodeProcess(process, &code)
	return code, err
}

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// elevate memunculkan popup UAC dan menunggu jawabannya.
func elevate(file, args, dir string) (windows.Handle, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err == nil {
		defer windows.CoUninitialize()
	}
	const (
		noCloseProcess = 0x40  // SEE_MASK_NOCLOSEPROCESS
		noAsync        = 0x100 // SEE_MASK_NOASYNC
		noUI           = 0x400 // SEE_MASK_FLAG_NO_UI
	)
	info := struct { // SHELLEXECUTEINFOW
		size, mask              uint32
		window                  windows.Handle
		verb, file, params, dir *uint16
		show                    int32
		instance                windows.Handle
		idList                  uintptr
		class                   *uint16
		classKey                windows.Handle
		hotKey                  uint32
		icon                    windows.Handle
		process                 windows.Handle
	}{
		mask: noCloseProcess | noAsync | noUI, verb: windows.StringToUTF16Ptr("runas"), file: windows.StringToUTF16Ptr(file),
		params: windows.StringToUTF16Ptr(args), dir: windows.StringToUTF16Ptr(dir), show: windows.SW_HIDE,
	}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		return 0, err
	}
	return info.process, nil
}
