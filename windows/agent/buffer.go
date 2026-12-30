package agent

// maxBuffer adalah output terakhir yang disimpan setiap terminal, untuk Jentera yang
// tersambung lagi dan untuk orang yang membuka sesi di PC.
const maxBuffer = 2 << 20

// buffer adalah ujung dari output yang tidak berakhir. Offset dihitung dari awal output.
type buffer struct {
	data  []byte
	start uint64 // offset data[0]
}

func (b *buffer) end() uint64 { return b.start + uint64(len(b.data)) }

func (b *buffer) write(p []byte) {
	b.data = append(b.data, p...)
	// Biarkan tumbuh sampai dua kali lipat, supaya kebanyakan tulisan tidak menyalin apa pun.
	if drop := len(b.data) - maxBuffer; len(b.data) > 2*maxBuffer {
		b.data = append(make([]byte, 0, 2*maxBuffer+64<<10), b.data[drop:]...)
		b.start += uint64(drop)
	}
}

// read menyalin paling banyak limit byte mulai dari after, atau dari awal buffer kalau
// bagian itu sudah terbuang atau belum pernah ada.
func (b *buffer) read(after uint64, limit int) (p []byte, offset uint64) {
	if after < b.start || after > b.end() {
		after = b.start
	}
	rest := b.data[after-b.start:]
	return append([]byte(nil), rest[:min(limit, len(rest))]...), after
}
