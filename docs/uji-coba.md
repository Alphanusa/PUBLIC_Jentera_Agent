# Uji coba script instalasi dan izin sudo

Tujuannya membuktikan bagian 6.9 dan 6.10 dari spesifikasi Jentera versi 2 sebelum aplikasinya dibangun. Semua uji berjalan di container dengan jaringan Docker internal, memakai kunci yang dibuat baru setiap kali berjalan.

## Kesimpulan

Rancangannya jalan di Ubuntu 22.04, 24.04 dan 26.04, termasuk dengan sudo-rs yang menjadi sudo bawaan 26.04. Ada beberapa bagian yang harus diubah dari spesifikasi supaya jalan atau aman, lihat [Perubahan dari spesifikasi](#perubahan-dari-spesifikasi).

## Cara kerja izin

1. Agent menjalankan `jentera-sudo -r "alasan" command argumen`.
2. `jentera-sudo` memanggil dirinya sendiri lewat `sudo`. Aturan sudoers hanya mengizinkan program ini.
3. Bagian root membuat permintaan berisi nonce acak, ID server, user, asal sesi, command persis, program yang akan dijalankan dan waktu kedaluwarsa.
4. Permintaan dikirim ke `~/.jentera/ID.sock`, dengan ID Jentera yang dimintai izin. Jentera meneruskan socket ini lewat koneksi SSH-nya dengan `ssh -R`.
5. Jentera menandatangani **byte permintaan itu persis seperti yang diterima** dengan kunci Ed25519.
6. Bagian root memeriksa tanda tangan terhadap permintaan yang ia simpan sendiri, lalu menjalankan command.

Izin yang dibuat untuk command, server atau pemanggilan lain tidak akan cocok dengan permintaan yang disimpan. Karena nonce-nya baru setiap kali, izin otomatis sekali pakai dan server tidak perlu menyimpan daftar izin yang sudah dipakai.

"Selalu izinkan command persis ini" tidak menyimpan apa pun di server. Jentera menandatangani setiap pemanggilan secara otomatis, sehingga tombol darurat langsung menahannya.

## Command interaktif

Bawaannya, command root tidak memegang terminal. Program yang bertanya atau meminta password butuh `-t`:

```bash
jentera-sudo -t passwd web
jentera-sudo docker run --rm -it binwiederhier/ntfy user hash   # -t otomatis
```

`docker` dan `podman` dengan `-it` memakai `-t` otomatis, kecuali dengan `-d`. Command yang tidak meminta terminal sengaja tidak mendapatkannya. Di terminal, banyak program membuka `less`, dan dari sana orang atau AI bisa membuka shell root yang tidak pernah disetujui.

Dengan `-t`, siapa pun yang bisa mengetik di terminal itu memberi input ke program root, termasuk AI, karena semua sesi memakai user OS yang sama. Untuk program yang bisa membuka shell, itu sama dengan akses root penuh. Karena itu:

1. Permintaannya membawa `terminal: true`, dan layar izin harus memperingatkannya.
2. "Selalu izinkan" tidak boleh menjawabnya, karena yang diketik berbeda setiap kali.
3. Tanda tangannya memakai konteks tersendiri. Jentera lama yang belum mengenal `terminal` tidak bisa memperingatkan user-nya, jadi izinnya ditolak dengan pesan untuk memperbarui Jentera.

Yang diketik tidak ikut dikirim ke Jentera lewat permintaan izin. Rekaman terminal menyimpan apa yang tampil di layar, jadi password tetap tersembunyi selama programnya tidak menampilkannya. Password yang ditulis sebagai argumen command akan tampil di layar izin dan tersimpan di catatan.

Environment, folder kerja, dan program tetap diperiksa seperti biasa. Hanya `TERM` yang diambil dari pemanggil.

## Asal sesi

Permintaan membawa dua keterangan supaya layar persetujuan bisa menampilkan sesi dan AI yang meminta:

| Field | Sumber | Bisa dipalsukan agent |
|---|---|---|
| `session_id` | Environment `JENTERA_SESSION`, diisi Jentera saat membuka sesi. Huruf, angka, `_` dan `-`, paling panjang 64 karakter | Ya |
| `login_id` | Nomor login SSH dari kernel, `/proc/self/sessionid`, dibaca bagian root | Tidak secara langsung, lihat di bawah |

Yang harus dilakukan Jentera:

1. Buka setiap sesi lewat login SSH tersendiri, dengan `JENTERA_SESSION` di environment. Kalau memakai tmux, jalankan server tmux terpisah untuk tiap sesi (`tmux -L ID`), karena semua proses di satu server tmux mewarisi login yang memulainya.
2. Saat membuka sesi, baca `/proc/self/sessionid` dan simpan bersama ID sesinya. Nomor ini mulai lagi setelah reboot, jadi simpan juga `/proc/sys/kernel/random/boot_id`.
3. Saat permintaan datang, cocokkan `login_id` dengan nomor milik `session_id`. Kalau berbeda, tampilkan "asal sesi tidak cocok". Kalau `login_id` kosong, tampilkan "asal sesi tidak bisa diperiksa".

Keduanya bukan dasar izin. Semua sesi memakai user OS yang sama, jadi agent di satu sesi bisa menyuruh proses di sesi lain, misalnya lewat socket tmux, dan permintaannya akan terlihat berasal dari sesi itu. Pemisahan yang sungguhan membutuhkan user OS berbeda untuk tiap sesi. `login_id` kosong di server yang tidak mencatat audit, misalnya di dalam container.

## Beberapa Jentera di satu server

Setiap Jentera punya key SSH dan kunci izin sendiri, jadi private key tidak pernah dipindahkan. Menjalankan script dari Jentera kedua menambahkan foldernya tanpa mengubah milik yang pertama.

| Lokasi | Isi |
|---|---|
| `/etc/jentera/ID/` | `nama`, `login.pub`, `server-id`, `versi`, dan `izin.pub` kalau sudo aktif untuk Jentera itu |
| `/etc/jentera/user`, `/etc/jentera/dibuat` | User yang dipakai bersama, dan catatan bahwa user itu dibuat script |
| `/etc/ssh/jentera/authorized_keys` | Dibangun dari semua `login.pub` |
| `~/.jentera/ID.sock` | Socket permintaan izin milik tiap Jentera |

Aturan untuk Jentera:

1. ID dibuat sekali secara acak untuk setiap Jentera, misalnya UUID, dan tidak berubah. Isinya huruf kecil, angka dan `-`. Nama paling panjang 40 karakter: huruf, angka, spasi, titik, `_` dan `-`.
2. Buka sesi dengan `JENTERA_ID` di samping `JENTERA_SESSION`. Kalau server dipakai beberapa Jentera, `jentera-sudo` menolak permintaan tanpa `JENTERA_ID`.
3. Teruskan socket ke `~/.jentera/ID.sock`.
4. Tolak permintaan yang `jentera_id` atau `server_id`-nya bukan milik sendiri.
5. Jangan menyetujui secara otomatis ("Selalu izinkan") permintaan yang `login_id`-nya bukan login milik Jentera itu, karena bisa berasal dari sesi Jentera lain.

`jentera-sudo` dan pengaturan SSH dipakai bersama. Script dari Jentera yang lebih lama tidak menurunkan versinya, dan field permintaan hanya boleh ditambah supaya Jentera lama tetap bisa memakainya.

Mencabut akses, tanpa membutuhkan Jentera-nya:

```bash
curl -fsSL https://raw.githubusercontent.com/Alphanusa/PUBLIC_Jentera_Agent/master/install.sh -o install.sh
sudo bash install.sh daftar
sudo bash install.sh cabut ID
sudo bash install.sh cabut-semua
```

Batasannya, karena semua Jentera memakai user OS yang sama:

- AI dari satu Jentera bisa membaca dan mengubah file, login akun AI, serta sesi dari Jentera lain.
- AI dari satu Jentera bisa meminta sudo ke Jentera lain. Command tetap tidak jalan tanpa persetujuan di Jentera yang dimintai.
- Proses yang ditinggalkan Jentera yang dicabut tetap berjalan, dan `cabut` hanya bisa memutus koneksi SSH semua Jentera sekaligus. Jentera lain harus tersambung ulang.
- Jentera yang harus benar-benar terpisah membutuhkan server lain. Script ini belum mendukung dua user OS di satu server.

## User yang sudah ada

- **Dibuat oleh script:** key langsung ditambahkan.
- **Bukan buatan script:** script menampilkan namanya, memperingatkan kalau user itu anggota grup seperti `sudo` atau `docker`, lalu meminta konfirmasi. Password, grup dan key lamanya tidak diubah, dan uninstall tidak menghapus user itu.

Untuk user yang bukan buatan script, key lama di `~/.ssh/authorized_keys` harus tetap berlaku. Akibatnya, AI yang bekerja sebagai user itu bisa menambah key login sendiri, dan pembatasan SSH lain juga tidak dipasang. Pakai user baru kalau ini tidak diinginkan.

## Yang diuji

Daftar lengkap ada di `test/uji.py`, dan setiap kasus mencetak `LULUS` atau `GAGAL`.

| Kelompok | Isi |
|---|---|
| Instalasi | Unduhan terpotong, link sekali pakai, jawaban dari `/dev/tty`, bawaan tidak, tanpa terminal, file unduhan yang tidak cocok, kepemilikan file |
| Izin yang sah | Jalan sebagai root, exit code, argumen dengan karakter khusus, pembatalan, izin permanen, tombol darurat |
| Penolakan | Ditolak user, tanpa tanda tangan, kunci lain, command lain, server lain, izin dipakai ulang, kedaluwarsa, SSH putus |
| Melewati batas | Mengubah file root, menambah key login, sudo langsung, mengganti program, PATH, stdin, environment, ulimit, terminal, symlink socket |
| Command interaktif | Password yang tidak tampil, shell root, `docker run -it`, Ctrl+C, terminal yang ditutup, Jentera yang belum mengenal `-t` |
| Instalasi ulang | Hasil sama, pengaturan dipertahankan, sudo dicabut, username lama, pengaturan SSH bentrok |
| Beberapa Jentera | Penambahan, pemilihan tujuan izin, izin dari Jentera lain, versi berbeda, ID bentrok, pencabutan, uninstall penuh |
| systemd | Pemasangan di server dengan systemd, lalu izin sudo dan nomor login setelah reboot |

## Perubahan dari spesifikasi

| Spesifikasi | Temuan | Yang dipakai |
|---|---|---|
| Socket diteruskan lewat SSH | OpenSSH menolak penerusan socket kalau `AllowTcpForwarding no` | `AllowTcpForwarding remote` dengan `PermitListen none`. Port TCP tetap tertutup di kedua arah |
| Pengaturan di `sshd_config.d/jentera.conf` | Block `Match` lain yang dibaca lebih dulu akan menang | Nama file `00-jentera.conf`. Script memeriksa hasil akhirnya dengan `sshd -T`, lalu mengembalikan pengaturan lama kalau tidak berlaku |
| Izin memuat command dan masa berlaku | Mencocokkan isi izin satu per satu rawan terlewat, dan jam server bisa berbeda dari jam Jentera | Tanda tangan atas seluruh permintaan. Batas waktu dihitung server dengan jam monotonik |
| Izin terikat pada command persis | Command yang sama bisa berakibat lain lewat stdin, environment, folder kerja atau terminal | Stdin kosong, environment bersih, berjalan dari `/`, tanpa terminal kecuali diminta dengan `-t` |
| Tidak dibahas | Agent bisa mengganti program setelah izin diberikan | Program yang bisa diubah user `jentera` ditolak. Argumen berupa file yang bisa diubahnya dilaporkan di `writable_args` supaya layar izin memberi peringatan |
| Tidak dibahas | Agent yang dihentikan bisa meninggalkan command root tetap berjalan. Di Ubuntu 22.04, sudo mengabaikan sinyal dari grup prosesnya sendiri | Command root menerima `SIGTERM` begitu pemanggilnya berhenti, termasuk karena `SIGKILL` |
| Tidak dibahas | Root yang membuka file di home `jentera` bisa dibelokkan dengan symlink | Socket dibuka dan foldernya dibuat dengan hak user `jentera` |

Permintaan juga membawa `session_id` dan `login_id`, yang belum ada di spesifikasi.

## Akibat bagi pemakaian

- Command interaktif butuh [`-t`](#command-interaktif). Kalau programnya punya opsi untuk tidak bertanya, lebih baik pakai itu, misalnya `apt-get install -y nginx`.
- Isi file harus ada di command atau di file yang disebut di command. `echo x | jentera-sudo tee file` akan menulis file kosong.
- Path harus lengkap, karena command berjalan dari `/`.
- Tanpa `-t`, output tidak berwarna, karena command tidak memegang terminal.

## Batasan

- `writable_args` hanya peringatan. Path di dalam teks seperti `bash -c "sh /home/jentera/x"` tidak terdeteksi, jadi user tetap harus membaca command-nya.
- Command yang sudah disetujui berkuasa penuh. Tidak ada pembatasan setelah tanda tangan cocok.
- Kunci penanda tangan ada di Jentera. Kalau Jentera dibobol, izin bisa dipalsukan.
- Layar izin harus menampilkan karakter tak terlihat dan karakter pengubah arah teks secara eksplisit.
- Pembatalan mengirim `SIGTERM`. Command yang mengabaikannya tetap berjalan. Dengan `-t`, pembatalan lewat Ctrl+C atau menutup terminal, sama seperti `sudo` biasa.
- Satu server hanya mendukung satu user OS untuk Jentera.

## Belum diuji

- Debian, dan distro lain di luar Ubuntu.
- Server ARM64. Programnya berhasil di-build, tetapi belum dijalankan.
- Unduhan lewat HTTPS. Uji ini memakai HTTP di jaringan internal.
- Pembaruan yang ditandatangani Jentera, pemasangan tmux dan Git, serta Docker rootless. Bagian ini belum dibuat.
