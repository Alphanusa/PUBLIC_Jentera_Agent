# Agent Windows

Package Go yang membuat PC Windows bisa dikendalikan dari Jentera. Package ini bukan program tersendiri: aplikasi desktop Jentera menjalankannya di dalam prosesnya sendiri dan menyediakan tampilannya (menu "PC ini").

| Path | Isi |
|---|---|
| `agent` | Pendaftaran PC, koneksi ke Jentera, terminal, dan file |
| `cmd/jentera-admin` | Program kecil untuk menjalankan satu command sebagai Administrator lewat popup UAC |

## Cara kerja

- PC yang menghubungi Jentera, lewat WebSocket keluar. Tidak ada SSH server yang dipasang, port yang dibuka, atau akun Windows baru.
- Di dalam WebSocket itu, pesannya memakai format protokol SSH. Kedua pihak saling memeriksa kunci, sehingga PC hanya menerima perintah dari Jentera tempat ia didaftarkan.
- Satu PC bisa terdaftar di beberapa Jentera. Kunci, terminal, dan sakelarnya terpisah, dan satu Jentera tidak bisa melihat terminal milik Jentera lain.
- Pendaftaran memakai login Jentera yang sudah ada di aplikasi desktop. User butuh izin `server:write`.
- Orang di depan PC bisa melihat semua terminal yang dibuka Jentera, mengambil alih, dan menghentikannya.

Protokolnya dijelaskan di `docs/agent-windows.md` di repo backend.

## Memakai package

```go
a, err := agent.New(agent.Options{
	Dir:       dir,       // folder data, tidak berisi rahasia
	HelperDir: helperDir, // folder jentera-admin.exe
	Version:   version,
	Secrets:   secrets,   // Windows Credential Manager
})
err = a.Start(ctx)
link, err := a.Register(ctx, "https://jentera.contoh.id", "PC Studio", "", loggedInClient)
err = a.SetEnabled(true)
```

`jentera-admin.exe` harus dibuat dan dipasang bersama aplikasi desktop:

```bash
GOOS=windows go build -o jentera-admin.exe github.com/alphanusa/public_jentera_agent/windows/cmd/jentera-admin
```

## Batasan

- AI di dalam terminal bisa membaca dan mengubah semua file akun Windows yang sedang login. Tampilkan peringatan sebelum menyalakannya.
- Terminal berhenti kalau aplikasi desktop ditutup atau diperbarui.
- Agent menolak menyala kalau aplikasi desktop berjalan sebagai Administrator.
- Command yang sudah disetujui lewat UAC berjalan sebagai Administrator. Menghentikan terminalnya belum tentu menghentikan program yang dibuka command itu.
- `.exe` tanpa tanda tangan bisa memunculkan peringatan SmartScreen.

## Pengujian

```bash
cd windows
go test ./...
```

Tesnya memakai Jentera tiruan. Di Linux dan macOS, tes berjalan dengan `sh` untuk memeriksa protokolnya saja. ConPTY, PowerShell, dan `jentera-admin` hanya diuji di Windows, lewat `.github/workflows/windows.yml`. Popup UAC tidak bisa dijawab di CI, jadi harus dicoba manual di PC.
