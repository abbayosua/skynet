# Web UI Skynet

Skynet bisa menampilkan sesi TUI yang sedang aktif di browser lokal. TUI tetap
menjadi klien utama; browser hanya jendela tambahan untuk melihat dan
mengendalikan sesi yang sama.

## Menjalankan

```bash
skynet --web 8776
```

Tanpa URL bertoken (opsional):

```bash
skynet --web 8776 --web-no-token
```

Yang terjadi:

1. TUI berjalan seperti biasa.
2. Server web dibuka di `127.0.0.1:8776`. Kalau port itu sudah dipakai, Skynet
   otomatis mencoba port berikutnya (`8777`, `8778`, ...).
3. Browser default otomatis dibuka. Tanpa `--web-no-token`, URL-nya berisi token.
4. Jika browser tidak terbuka, salin baris `Web mirror: ...` dari TUI.

`--web-no-token` mematikan pengecekan token dan pengecekan Host, jadi bisa
diakses lewat host/tunnel apa pun. Contoh Cloudflare quick tunnel:

```bash
cloudflared tunnel --url http://127.0.0.1:2230
```

Ini **tidak aman untuk publik**: siapa pun yang punya URL bisa mengirim prompt,
menjalankan tool, dan menjawab permission sebagai user kamu.

Catatan: quick tunnel Cloudflare menahan (buffer) Server-Sent Events sampai
stream ditutup, jadi koneksi bisa terlihat macet. Browser otomatis beralih ke
mode `polling` dan mengambil state berkala saat event stream diam, jadi balasan
tetap muncul tanpa refresh.

Hentikan dengan menutup TUI atau menekan `Ctrl+C`. Server web ikut berhenti.

## Cara pakai

### Melihat sesi

Web selalu mengikuti sesi yang sedang dibuka di TUI:

- ganti sesi di TUI, web ikut pindah;
- tidak ada pemilih sesi di web;
- daftar pesan, status agent, todo, provider, dan model ikut tersinkron;
- persentase context window tampil di header, sama seperti indikator di TUI.

### Ganti sesi

Panel **Session** di sidebar bisa dipakai untuk berpindah sesi atau membuat
sesi baru tanpa kembali ke TUI:

- pilih sesi dari dropdown untuk berpindah;
- klik **New session** saat context window sudah penuh atau ingin topik baru;
- TUI dan web tetap mengikuti sesi yang sama setelah berpindah.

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

## API untuk agent lain (/api/v1)

Server yang sama juga melayani API JSON per sesi untuk dikontrol agent/AI lain.
Berbeda dengan `/api/state` mirror yang mengembalikan seluruh riwayat, API ini
mengembalikan delta dan hasil run saja, jadi context agent pemanggil tidak
habis untuk riwayat penuh. API menempel ke TUI yang sedang berjalan: sesi,
model, dan config mengikuti proses TUI tersebut. Tanpa `--web-no-browser`,
browser tetap dibuka otomatis; tambahkan flag itu untuk mode API saja.

```bash
skynet --web 8776 --web-no-token --web-no-browser
cloudflared tunnel --url http://127.0.0.1:8776   # opsional, expose publik
```

Contoh alur:

```bash
# Buat sesi sendiri (tidak meng-switch TUI kecuali "follow":true)
curl -XPOST $URL/api/v1/sessions -d '{"title":"agent luar"}'

# Kirim prompt dan tunggu selesai (maks 55 detik per panggilan)
curl -XPOST $URL/api/v1/sessions/<id>/prompt \
  -H 'Idempotency-Key: kirim-1' \
  -d '{"text":"analisa repo ini","wait_s":55}'
# -> {"run_id":"...","status":"done","text":"<balasan assistant>",...}
# -> 202 {"status":"running"} kalau belum selesai

# Lanjutkan polling run, atau ambil pesan baru sejak cursor
curl $URL/api/v1/runs/<run_id>
curl "$URL/api/v1/sessions/<id>/messages?after=120&limit=50"

# Batalkan dan jawab permission
curl -XPOST $URL/api/v1/runs/<run_id>/cancel
curl -XPOST $URL/api/v1/runs/<run_id>/permissions/<perm_id> -d '{"action":"allow"}'
```

Catatan:

- Satu sesi hanya boleh satu run aktif. Prompt kedua dibalas `409` dengan
  `{"error":{"code":"session_busy","retryable":true}}`.
- Run yang menunggu permission berstatus `waiting_permission` dan memuat daftar
  permission di responsnya. Permission yang sama bisa dijawab dari TUI; yang
  menjawab duluan menang.
- Setiap respons sesi dan run membawa `context{used,limit,percent}` dan
  `cursor` (nomor pesan terakhir), supaya pemanggil cukup menyimpan cursor.
- Tanpa auth sama sekali dalam mode `--web-no-token`: siapa pun yang bisa
  menjangkau URL/tunnel mengendalikan agent. Mode token biasa tetap berlaku
  untuk semua route `/api/v1`.

## Keamanan

- Server hanya mendengarkan di `127.0.0.1`, bukan jaringan luar.
- Secara default setiap proses memakai token acak. Token disimpan sebagai
  cookie `HttpOnly`, `SameSite=Strict`, dan dinamai per port supaya beberapa
  instance tidak saling menimpa.
- Dengan `--web-no-token`, token dan pembatasan Host dimatikan: siapa pun yang
  bisa menjangkau port atau tunnel itu bisa mengirim prompt, membatalkan agent,
  dan menjawab permission. Gunakan hanya di lingkungan yang dipercaya.
- Tanpa `--web-no-token`, Host dan Origin diminta tetap loopback. Dengan
  `--web-no-token`, Host bebas tetapi Origin tetap harus sama dengan Host untuk
  request non-GET.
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
- Slash command, ganti model, dan dialog lanjutan tetap dilakukan dari TUI.
  Sesi bisa diganti atau dibuat dari web lewat panel **Session**.
- Token hanya berlaku untuk proses yang sedang berjalan. Setelah restart,
  URL/cookie lama tidak berlaku; pakai URL baru dari TUI.

## Troubleshooting

**Port sudah dipakai**

Skynet otomatis mencoba port berikutnya. Cek baris `Web mirror: ...` di TUI
untuk URL dan port yang benar-benar dipakai.

**Browser tidak terbuka**

Salin URL `Web mirror: ...` dari TUI ke browser.

**401 atau 403**

Buka ulang URL bertoken dari TUI, atau jalankan dengan `--web-no-token`.
Pastikan mengakses `127.0.0.1` atau `localhost`, dan tidak ada proxy yang
mengubah header `Host`/`Origin`.

**Halaman kosong setelah restart**

Token lama sudah tidak valid. Ambil URL baru dari TUI.

**Error mode client/server**

Hapus environment `SKYNET_CLIENT_SERVER` dan `CRUSH_CLIENT_SERVER`, lalu
jalankan ulang `skynet --web PORT`.
