# Web UI Skynet

Skynet bisa menampilkan sesi TUI yang sedang aktif di browser lokal. TUI tetap
menjadi klien utama; browser hanya jendela tambahan untuk melihat dan
mengendalikan sesi yang sama.

## Menjalankan

```bash
skynet --web 8776
```

Yang terjadi:

1. TUI berjalan seperti biasa.
2. Server web dibuka di `127.0.0.1:8776`.
3. Browser default otomatis dibuka dengan URL bertoken.
4. Jika browser tidak terbuka, salin baris `Web mirror: ...` dari TUI.

Hentikan dengan menutup TUI atau menekan `Ctrl+C`. Server web ikut berhenti.

## Cara pakai

### Melihat sesi

Web selalu mengikuti sesi yang sedang dibuka di TUI:

- ganti sesi di TUI, web ikut pindah;
- tidak ada pemilih sesi di web;
- daftar pesan, status agent, todo, provider, dan model ikut tersinkron.

### Mengirim prompt

1. Tulis prompt di kotak bawah.
2. Klik **Send**, atau tekan `Ctrl+Enter` / `Cmd+Enter`.

Jika agent sedang sibuk, prompt masuk antrean sesi. Prompt dari web dan TUI
berada di percakapan yang sama.

### Membatalkan agent

Klik **Cancel** saat agent sedang berjalan. Tombol aktif hanya ketika sesi
sedang sibuk.

### Menyetujui permission

Saat agent meminta izin, kartu permission muncul di panel kanan:

- **Allow once**: izinkan sekali;
- **Allow for session**: izinkan tool/aksi yang sama selama sesi;
- **Deny**: tolak permintaan.

Keputusan dari web langsung tersinkron ke TUI. Sebaliknya, keputusan dari TUI
juga menghapus kartu di web.

### Melihat detail

- Teks jawaban tampil langsung saat streaming.
- Penalaran, tool call, dan hasil tool bisa dibuka lewat elemen lipat.
- Todo dan status agent ada di sidebar.
- Beberapa tab browser boleh dibuka bersamaan; semuanya menerima event yang
  sama.

## Keamanan

- Server hanya mendengarkan di `127.0.0.1`, bukan jaringan luar.
- Setiap proses memakai token acak. Token disimpan sebagai cookie `HttpOnly`,
  `SameSite=Strict`.
- Host dan Origin diminta tetap loopback.
- Jangan bagikan URL bertoken. Siapa pun yang punya token bisa mengirim prompt,
  membatalkan agent, dan menjawab permission.
- Aset UI disajikan lokal; tidak memakai CDN.

Jika perlu mengakses dari komputer lain, gunakan SSH tunnel:

```bash
ssh -L 8776:127.0.0.1:8776 user@host
```

Lalu buka URL bertoken yang ditampilkan TUI di mesin remote, dengan host
`127.0.0.1` di mesin lokal.

## Batasan

- Hanya mode lokal. `--web` ditolak jika `SKYNET_CLIENT_SERVER=1` atau
  `CRUSH_CLIENT_SERVER=1`.
- TUI harus tetap berjalan; web bukan mode headless.
- Slash command, ganti model, dialog, dan manajemen sesi tetap dilakukan dari
  TUI.
- Token hanya berlaku untuk proses yang sedang berjalan. Setelah restart,
  URL/cookie lama tidak berlaku; pakai URL baru dari TUI.

## Troubleshooting

**Port sudah dipakai**

Pilih port lain:

```bash
skynet --web 8777
```

**Browser tidak terbuka**

Salin URL `Web mirror: ...` dari TUI ke browser.

**401 atau 403**

Buka ulang URL bertoken dari TUI. Pastikan mengakses `127.0.0.1` atau
`localhost`, dan tidak ada proxy yang mengubah header `Host`/`Origin`.

**Halaman kosong setelah restart**

Token lama sudah tidak valid. Ambil URL baru dari TUI.

**Error mode client/server**

Hapus environment `SKYNET_CLIENT_SERVER` dan `CRUSH_CLIENT_SERVER`, lalu
jalankan ulang `skynet --web PORT`.
