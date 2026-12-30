// jentera-admin menjalankan satu command sebagai root, setelah orang di depan komputer
// menyetujuinya di popup polkit milik sistem.
//
//	jentera-admin apt install -y godot3
//
// Seperti di Windows, command tidak dijalankan dari folder yang sedang aktif.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] == "" || os.Args[1][0] == '-' {
		fmt.Fprintln(os.Stderr, "Pemakaian: jentera-admin COMMAND [ARGUMEN...]\n"+
			"Command dijalankan dari folder home milik root, jadi tulis path lengkap.\n"+
			`Untuk beberapa command: jentera-admin sh -c "..."`)
		os.Exit(64)
	}
	path, err := exec.LookPath("pkexec")
	if err != nil {
		fmt.Fprintln(os.Stderr, "pkexec tidak ada di komputer ini. Pasang paket pkexec atau polkit.")
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "Menunggu persetujuan di popup administrator di komputer ini.")
	// Tanpa opsi ini, pkexec yang tidak menemukan popup akan meminta password di terminal ini,
	// sehingga password-nya lewat Jentera.
	err = syscall.Exec(path, append([]string{"pkexec", "--disable-internal-agent"}, os.Args[1:]...), os.Environ())
	fmt.Fprintln(os.Stderr, "jentera-admin:", err)
	os.Exit(1)
}
