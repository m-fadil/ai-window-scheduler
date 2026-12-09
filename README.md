# AI window scheduler

Satu container, banyak akun. Pada setiap slot (default **07.59 dan 13.00
Asia/Jakarta**) scheduler mengirim satu pesan ringan per akun lewat CLI native
Codex, Claude Code, atau omp. Ini penjadwal request, bukan pengelola kuota:
respons sukses tidak membuktikan window baru dimulai. Request lain pada akun
yang sama, batas mingguan, dan kebijakan provider tetap berlaku.

## Struktur

| Bagian | Isi |
|---|---|
| `cmd/awsched` | Satu binary Go: scheduler + UI web + `healthcheck`. |
| `internal/engine` | Slot, claim, catch-up, konkurensi, healthcheck agregat. |
| `internal/provider` | Cara memanggil tiap CLI, isolasi per akun, parser hasil. |
| `internal/runner` | Eksekusi terbatas waktu dan output, kill process group. |
| `internal/store` | SQLite (pure Go): akun, status slot, riwayat, pengaturan. |
| `internal/web` | UI server-rendered; htmx hanya untuk polling status. |
| `Dockerfile` | Multi-stage: binary Go + binary CLI vendor (tanpa Node/Bun). |

Image berisi Codex 0.166.0, Claude Code 2.1.317, omp 18.18.6 sebagai binary
standalone dengan versi dipin. Codex dan Claude diverifikasi sha256 saat build;
installer omp memverifikasi sha256 dari build service-nya. Auto-update Claude
dimatikan (`DISABLE_UPDATES=1`); `/usr/local/bin` dimiliki root sehingga user
container tidak dapat menimpa binary.

## Menjalankan

Repo ini hanya berisi kode dan `Dockerfile`. `compose.yaml` dan `.env.example`
ada di stack `docker-stacks/ai-window-scheduler` dan hanya **menjalankan** image;
compose tidak membangunnya. Bangun image di repo ini dulu, dengan tag yang sama
dengan `AI_WINDOW_SCHEDULER_IMAGE` (default `ai-window-scheduler:local`):

```sh
# di repo ini
docker build -t ai-window-scheduler:local .

# di stack
cd ../docker-stacks/ai-window-scheduler
cp .env.example .env           # opsional
docker compose up -d
docker compose exec scheduler cat /data/admin-token   # bila ADMIN_TOKEN tidak diisi
```

Buka `http://127.0.0.1:8080` dan masuk dengan token admin. UI hanya dipublikasikan
ke loopback host; untuk akses jarak jauh pakai VPN (misalnya Tailscale) atau
reverse proxy dengan TLS. Jangan membuka port ini ke internet.

## Akun dan kredensial

Satu akun = satu direktori kredensial `/data/acc/<id>/`. CLI berjalan dengan
`HOME` dan variabel config-dir (`CODEX_HOME`, `CLAUDE_CONFIG_DIR`) yang menunjuk
ke direktori itu, dengan environment bersih: kredensial di environment scheduler
tidak diwariskan. Jadi `codex-1`, `codex-2`, `claude-1`, dan seterusnya tidak
saling berbagi login.

Dua cara mengisi kredensial per akun di halaman akun:

- **Log in from here** (disarankan, Codex dan Claude): UI menjalankan login
  native dan menampilkan tautan serta kode. Codex memakai device code; Claude
  meminta kode dari browser yang ditempel kembali lewat kolom *Send*. Tidak ada
  salinan token dari host.
- **Paste credentials**: `auth.json` (Codex), `.credentials.json` (Claude), atau
  baris `NAMA=nilai` untuk omp (`*_API_KEY`, `*_TOKEN`, `*_KEY`, `*_PAT`). Isi
  hanya divalidasi bentuknya, disimpan mode `0600`, dan tidak pernah ditampilkan
  lagi. Omp tidak mendukung login dari UI; login OAuth omp memerlukan terminal.

**Satu login hanya untuk satu pemakai.** Refresh token dirotasi oleh CLI. Bila
token yang sama dipakai CLI di host atau akun lain, salah satu sisi menjadi basi
dan sesi dicabut. Buat login khusus untuk scheduler.

Scheduler tidak memanggil endpoint OAuth dan tidak me-refresh token sendiri; CLI
native yang melakukannya setiap kali dijalankan. Bila refresh gagal permanen,
akun berstatus `failing` atau `needs login` dan login ulang diperlukan.

## Status

Badge di dashboard:

| Badge | Arti |
|---|---|
| `connected` | Kredensial ada dan request terjadwal terakhir berhasil. Bukan probe langsung. |
| `unverified` | Kredensial ada, belum pernah ada request. |
| `running` | Request sedang berjalan. |
| `failing` | Slot terakhir gagal atau terlewat, atau slot wajib belum selesai. |
| `needs login` | Kredensial tidak ada atau tidak terbaca. |
| `disabled` | Dilewati scheduler. |

Tombol **Check status** menjalankan perintah status native (`codex login status`,
`claude auth status`) tanpa memakai kuota; hasilnya bukan jaminan server menerima
token. **Run now** mengirim request nyata dan memakai kuota. Riwayat per akun
menyimpan 200 request terakhir (hasil, durasi, token, 20 baris keluaran bila gagal).
Perlakukan keluaran kegagalan sebagai data privat.

## Pengaturan

Halaman *Settings*: jam slot, zona waktu, jendela catch-up, timeout request,
jumlah akun paralel, stagger awal acak, effort dan prompt default, serta webhook
kegagalan opsional (satu POST JSON `{account,event,message,text}` saat slot gagal
atau terlewat; tanpa retry). Model, effort, dan prompt dapat ditimpa per akun.

Environment hanya mengisi nilai awal saat start pertama: `SCHEDULE_TIMES`, `TZ`,
`CATCH_UP_SECONDS`, `REQUEST_TIMEOUT`, `CONCURRENCY` (6), `START_STAGGER_SECONDS`
(3), `PROMPT`, `EFFORT`. Selanjutnya UI yang berlaku. Lainnya: `ADMIN_TOKEN`
(minimal 16 karakter), `LISTEN` (default `0.0.0.0:8080` di container),
`DATA_DIR` (`/data`). Mengubah jam atau zona waktu memulai ulang pelacakan slot
dari saat itu; riwayat dipertahankan.

Bila jumlah akun melebihi konkurensi, UI memperingatkan: dalam kasus terburuk
batch terakhir mulai setelah jendela catch-up dan slotnya tercatat terlewat.

## Jadwal, catch-up, dan jaminan pengiriman

Dipertahankan dari scheduler sebelumnya, kini per akun:

- Slot boleh dimulai hingga `CATCH_UP_SECONDS` setelah jadwal (default 60 detik),
  juga setelah restart. Slot yang lebih lama tidak dikejar; setelah scheduler
  pernah mengamati jadwal, slot terlewat dicatat sebagai kegagalan. Instalasi atau
  akun baru di luar grace window menunggu slot berikutnya.
- Claim slot di-commit ke SQLite (`synchronous=FULL`) **sebelum** CLI dijalankan.
  Slot yang sudah diklaim tidak diulang, termasuk bila proses mati sebelum respons
  disimpan: **at-most-once attempt per slot**, bukan exactly-once. CLI sendiri
  mungkin melakukan retry internal. Tidak ada retry loop scheduler.
- Start tiap akun diacak sampai `START_STAGGER_SECONDS` (dibatasi setengah jendela
  catch-up) agar tidak menembak provider pada detik yang sama.
- Satu lock per akun mencegah request tumpang tindih (run manual yang bertabrakan
  ditolak). Satu lock daemon pada volume mencegah dua container menjadwalkan; yang
  kedua menunggu sebagai standby.
- Run manual di grace window mengambil slot yang belum diklaim; di luar grace
  window ia request tambahan dan tidak menutupi kegagalan slot terjadwal.
- Perubahan jam mundur tidak mengulang slot. Jam host harus benar.
- Database yang tidak terbaca membuat scheduler berhenti, bukan direset diam-diam.

Timeout default 90 detik. Shutdown atau timeout mengirim SIGTERM ke process
group, menunggu 5 detik, lalu SIGKILL untuk sisa proses termasuk turunannya.
Keluaran CLI dibatasi 1 MiB; melewati batas dianggap gagal. Exit code nol tanpa
hasil model yang valid tetap dianggap gagal.

## Healthcheck

`awsched healthcheck` (dijalankan Compose tiap 30 detik) membaca database dan
berstatus `unhealthy` bila ada akun aktif yang kredensialnya tidak ada, request
terakhir atau slot terjadwal gagal/terlewat, atau slot wajib belum berhasil
melewati `CATCH_UP + TIMEOUT + 10` detik. Pesan menyebut akun yang bermasalah.
`/healthz` di UI hanya menjawab `ok` atau `unhealthy` tanpa detail. Healthcheck
lokal tidak membuktikan token diterima server. `restart: unless-stopped`
menghidupkan ulang container yang keluar; status unhealthy saja tidak memicu
restart dan tidak ada notifikasi selain webhook opsional.

## Keamanan UI

- Token admin wajib; sesi memakai cookie bertanda tangan HMAC, `HttpOnly`,
  `SameSite=Strict` (`Secure` di balik HTTPS), berlaku 12 jam. Percobaan login
  salah dibatasi 10 per menit.
- Request `POST` lintas-origin ditolak (cek `Origin`/`Sec-Fetch-Site`).
- CSP ketat (`default-src 'none'`, tanpa inline script/style); body form dibatasi
  512 KiB; kredensial tidak pernah dikirim balik ke browser.
- Direktori data dibuat `0700` dan berkas kredensial `0600` dimiliki UID 1000.
  Container tanpa privileged mode, tanpa Docker socket.

## Migrasi dari stack lama (`codex`, `claude`, `omp`)

Jalankan dari direktori stack. Hentikan stack lama dulu agar tidak ada dua pemakai
untuk satu refresh token:

```sh
docker compose stop codex claude omp
# salin ke volume baru (sesuaikan nama volume lama dan id akun)
docker compose run --rm --no-deps --user 0 -v ai-window-scheduler_codex-auth:/from:ro \
  --entrypoint sh scheduler -c '
    mkdir -p /data/acc/codex-1 && cp -a /from/auth.json /data/acc/codex-1/ &&
    chown -R 1000:1000 /data && chmod -R go-rwx /data'
```

Claude: `/from/.credentials.json` ke `/data/acc/claude-1/`. omp:
`/from/agent` ke `/data/acc/omp-1/home/.omp/agent`. Lalu buat akun dengan id yang
sama di UI. Status slot lama tidak dimigrasi; pelacakan dimulai dari saat akun
dibuat.

## Operasi dan pengembangan

Perintah `docker compose` dijalankan dari direktori stack
(`docker-stacks/ai-window-scheduler`):

```sh
docker compose down            # volume data dipertahankan
docker compose down -v         # menghapus kredensial DAN riwayat
docker compose logs -f scheduler
docker compose exec scheduler awsched healthcheck
```

Pengembangan dari repo ini, tanpa login atau request model:

```sh
go vet ./... && go test ./...
```

Setelah mengubah kode atau `ARG` versi CLI, bangun ulang image di repo ini lalu
buat ulang container dari direktori stack (compose tidak membangun image):

```sh
docker build -t ai-window-scheduler:local .
cd ../docker-stacks/ai-window-scheduler && docker compose up -d
```

Tag versi CLI dipatok sebagai `ARG` di `Dockerfile` (`CODEX_VERSION`/`SHA256`,
`CLAUDE_VERSION`/`SHA256`, `OMP_VERSION`). Mengganti versi Codex atau Claude
berarti mengganti hash-nya juga. Image tidak diverifikasi terhadap login nyata:
login browser, refresh token sungguhan, dan akses model membutuhkan akun
pengguna dan tidak termasuk pengujian otomatis.
