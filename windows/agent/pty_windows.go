package agent

import (
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// conPTY adalah pseudo console Windows.
type conPTY struct {
	in, out *os.File
	job     *job

	mu      sync.Mutex
	console windows.Handle // 0 setelah ditutup
}

func (z size) coord() windows.Coord { return windows.Coord{X: int16(z.cols), Y: int16(z.rows)} }

func startPTY(line command, dir string, env []string, z size) (_ ptyFile, err error) {
	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		return nil, err
	}
	p := &conPTY{in: os.NewFile(uintptr(inWrite), "conpty"), out: os.NewFile(uintptr(outRead), "conpty")}
	defer func() {
		if err != nil {
			_ = p.out.Close() // lebih dulu, karena menutup console menunggu output terbaca
			p.closeConsole()
			_ = p.in.Close()
			if p.job != nil {
				p.job.close()
			}
		}
	}()
	err = windows.CreatePseudoConsole(z.coord(), inRead, outWrite, 0, &p.console)
	// Console sudah punya salinannya. Kalau ini tidak ditutup, Read tidak pernah berakhir.
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	if err != nil {
		p.console = 0
		return nil, err
	}
	if p.job, err = newJob(); err != nil {
		return nil, err
	}

	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, err
	}
	defer attributes.Delete()
	// Atribut ini meminta nilai handle-nya langsung, bukan pointer ke handle.
	console := *(*unsafe.Pointer)(unsafe.Pointer(&p.console))
	if err = attributes.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, console, unsafe.Sizeof(p.console)); err != nil {
		return nil, err
	}
	startup := windows.StartupInfoEx{ProcThreadAttributeList: attributes.List()}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	// Tanpa ini, proses mewarisi stdout milik aplikasi kalau stdout itu dialihkan.
	startup.Flags = windows.STARTF_USESTDHANDLES

	path, err := windows.UTF16PtrFromString(line.path)
	if err != nil {
		return nil, err
	}
	args, err := windows.UTF16PtrFromString(line.line)
	if err != nil {
		return nil, err
	}
	folder, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, err
	}
	block, err := environmentBlock(env)
	if err != nil {
		return nil, err
	}
	// Ditahan dulu, supaya tidak ada turunan yang lahir sebelum masuk job.
	const flags = windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_SUSPENDED
	var process windows.ProcessInformation
	if err = windows.CreateProcess(path, args, nil, nil, false, flags, block, folder, &startup.StartupInfo, &process); err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(process.Thread) }()
	if err = windows.AssignProcessToJobObject(p.job.handle, process.Process); err == nil {
		_, err = windows.ResumeThread(process.Thread)
	}
	if err != nil {
		_ = windows.TerminateProcess(process.Process, 1)
		_ = windows.CloseHandle(process.Process)
		return nil, err
	}
	go func() {
		_, _ = windows.WaitForSingleObject(process.Process, windows.INFINITE)
		_ = windows.CloseHandle(process.Process)
		// Output terakhir dikirim dulu, lalu Read berakhir.
		p.closeConsole()
	}()
	return p, nil
}

func (p *conPTY) closeConsole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.console != 0 {
		windows.ClosePseudoConsole(p.console)
		p.console = 0
	}
}

func (p *conPTY) Read(b []byte) (int, error)  { return p.out.Read(b) }
func (p *conPTY) Write(b []byte) (int, error) { return p.in.Write(b) }

func (p *conPTY) Resize(z size) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.console == 0 {
		return nil
	}
	return windows.ResizePseudoConsole(p.console, z.coord())
}

func (p *conPTY) Kill() error { return p.job.kill() }

func (p *conPTY) Close() {
	p.closeConsole()
	_ = p.in.Close()
	_ = p.out.Close()
	p.job.close()
}

func environmentBlock(env []string) (*uint16, error) {
	var block []uint16
	for _, entry := range env {
		text, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, text...)
	}
	return &append(block, 0, 0)[0], nil
}
