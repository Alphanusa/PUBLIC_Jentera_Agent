# Agent untuk komputer Windows dan desktop Linux

Package Go yang membuat komputer Windows atau desktop Linux bisa dikendalikan dari Jentera. Package ini bukan program tersendiri: aplikasi desktop Jentera menjalankannya di dalam prosesnya sendiri dan menyediakan tampilannya (menu "Komputer ini"). Folder ini tetap bernama `windows` karena alamat import-nya sudah dipakai aplikasi desktop.

Server Linux tidak memakai package ini. Untuk server, lihat [README utama](../README.md).

| Path | Isi |
|---|---|
| `agent` | Pendaftaran komputer, koneksi ke Jentera, terminal, file, dan pemeriksaan risiko |
| `cmd/jentera-admin` | Program kecil untuk menjalankan satu command sebagai administrator lewat popup UAC atau polkit |

## Cara kerja

- Komputer yang menghubungi Jentera, lewat WebSocket keluar. Tidak ada SSH server yang dipasang, port yang dibuka, atau akun baru.
- Di dalam WebSocket itu, pesannya memakai format protokol SSH. Kedua pihak saling memeriksa kunci, sehingga komputer hanya menerima perintah dari Jentera tempat ia didaftarkan.
- Satu komputer bisa terdaftar di beberapa Jentera. Kunci, terminal, dan sakelarnya terpisah, dan satu Jentera tidak bisa melihat terminal milik Jentera lain.
- Pendaftaran memakai login Jentera yang sudah ada di aplikasi desktop. User butuh izin `server:write`.
- Komputer punya satu folder project, tempat AI menaruh pekerjaannya, bawaannya `projects` di folder home. Aplikasi desktop menggantinya dengan `SetProjectFolder`, dan semua Jentera yang tersambung langsung membacanya lagi. Ini bukan batas: AI tetap bisa membuka folder lain milik akun itu.
- Komputer punya daftar profil Codex dan Claude Code, berurutan menurut prioritas. Dua yang pertama ada adalah login bawaan komputer itu, dan profil lain login di folder `.jentera/ai/ID` di home. Setiap profil dipakai hanya oleh Jentera yang diizinkan dengan `AllowProfile`, dan awalnya tidak ada yang diizinkan. Jentera versi lama belum mengenal daftar ini dan selalu memakai login bawaan; `Link.Profiles` membedakannya. Daftar ini bukan batas keamanan: AI di dalam terminal bisa menjalankan program itu sendiri.
- Selama tersambung, git di terminal Jentera bisa meminta login GitHub ke Jentera lewat socket `.jentera/ID_JENTERA.git.sock` di home. Tidak ada token yang disimpan di komputer. Agent hanya meneruskan socket itu. Yang memasang setelan git di terminal dan menjawabnya adalah Jentera, seperti dijelaskan di `docs/github.md` di repo backend. Di komputer itu harus ada Git dan `curl`; Git for Windows sudah membawa keduanya.
- Orang di depan komputer bisa melihat semua terminal yang dibuka Jentera, mengambil alih, dan menghentikannya.

Protokolnya dijelaskan di `docs/agent-windows.md` di repo backend.

## Memakai package

```go
a, err := agent.New(agent.Options{
	Dir:       dir,       // folder data, tidak berisi rahasia
	HelperDir: helperDir, // folder jentera-admin
	Version:   version,
	Secrets:   secrets,   // Windows Credential Manager, atau Secret Service di Linux
})
err = a.Start(ctx)
link, err := a.Register(ctx, "https://jentera.contoh.id", "PC Studio", "", loggedInClient)
risks := agent.FindRisks(ctx) // tampilkan peringatannya sebelum menyalakan
err = a.SetEnabled(true)
```

Daftar profil diubah dengan `SaveProfile`, `AllowProfile`, `OrderProfiles`, dan `RemoveProfile`. `Run` menjalankan command di komputer ini dengan cara yang sama seperti untuk Jentera, misalnya untuk memeriksa login sebuah profil. Setelah login berubah, panggil `LoginChanged` supaya semua Jentera memeriksanya lagi.

`jentera-admin` harus dibuat dan dipasang bersama aplikasi desktop:

```bash
GOOS=windows go build -o jentera-admin.exe github.com/alphanusa/public_jentera_agent/windows/cmd/jentera-admin
GOOS=linux go build -o jentera-admin github.com/alphanusa/public_jentera_agent/windows/cmd/jentera-admin
```

## Hak administrator

`jentera-admin COMMAND` memunculkan popup milik sistem di komputer itu: UAC di Windows, polkit di Linux. Popup-nya memperlihatkan command yang diminta (di UAC lewat "Tampilkan detail"), dan password hanya diketik di popup itu, tidak pernah lewat Jentera. Di Linux, program ini membutuhkan `pkexec` dan desktop yang menyediakan popup polkit, misalnya GNOME atau KDE. Tanpa popup, command ditolak.

`agent.FindRisks` mencari jalan ke hak administrator yang tidak melewati popup:

| Nilai | Artinya |
|---|---|
| `Admin` | `sudo` di Linux tidak meminta password, atau UAC di Windows diatur ke "Never notify" |
| `Docker` | Akun ini bisa memakai Docker milik root di Linux, yang setara dengan hak root |

Pemeriksaan ini tidak menampilkan apa pun dan tidak meminta password.

## Batasan

- AI di dalam terminal bisa membaca dan mengubah semua file akun yang sedang login. Tampilkan peringatan sebelum menyalakannya.
- Terminal berhenti kalau aplikasi desktop ditutup atau diperbarui.
- Agent menolak menyala kalau aplikasi desktop berjalan sebagai Administrator atau root.
- Command yang sudah disetujui berjalan sebagai administrator. Menghentikan terminalnya belum tentu menghentikan program yang dibuka command itu.
- `.exe` tanpa tanda tangan bisa memunculkan peringatan SmartScreen.

## Pengujian

```bash
cd windows
go test ./...
```

Tesnya memakai Jentera tiruan, dan berjalan di Windows dan Linux lewat `.github/workflows/windows.yml`. Popup UAC dan polkit tidak bisa dijawab di CI, jadi harus dicoba manual.
