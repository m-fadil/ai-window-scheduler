# AI window scheduler

Satu binary Go, banyak akun. Pada setiap slot (default **07.59 dan 13.00
Asia/Jakarta**) scheduler mengirim satu request ringan per akun. Codex, Claude,
dan endpoint OpenAI-compatible dipanggil langsung lewat HTTP(S). Respons sukses
tidak membuktikan window kuota baru dimulai.

## Menjalankan

Image default berbasis `scratch`: hanya binary `awsched` dan sertifikat TLS.
Tidak ada server HTTP, shell, binary Codex, atau binary Claude. Untuk binary
Linux terpisah, host perlu menyediakan sertifikat CA:

```sh
docker build -t ai-window-scheduler:local .
# atau, tanpa Docker:
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o awsched ./cmd/awsched
```

Compose ada di `docker-stacks/ai-window-scheduler`, bukan di repo ini. Gunakan
tag yang sama dengan `AI_WINDOW_SCHEDULER_IMAGE`; hapus pemetaan `ports:` serta
variabel `LISTEN` dan `ADMIN_TOKEN` dari konfigurasi lama. Compose tidak
membangun image. Volume `/data` dimiliki UID 1000 di container.

```sh
cd ../docker-stacks/ai-window-scheduler
docker compose up -d
docker compose exec scheduler awsched add-account codex-1 codex
docker compose exec -T scheduler awsched import-credentials codex-1 < /path/to/auth.json
```

## Akun dan kredensial

Daftarkan akun dengan `awsched add-account ID codex [MODEL [EFFORT]]`,
`awsched add-account ID claude [MODEL]`, atau `awsched add-account ID custom`, lalu impor JSON dengan
`awsched import-credentials ID < FILE`. Tidak ada fitur login. Impor ulang
mengganti file akun tersebut saja. Jangan taruh token di argumen perintah,
source control, atau image.

`/data/credentials.json` adalah indeks per ID. Path di dalamnya relatif terhadap
`DATA_DIR`. Entri yang sudah dimigrasikan tidak memuat token. Impor menyimpan
isi asli tanpa mengubah format; direktori akun dibuat dengan mode `0700` dan file
ditulis atomik dengan mode `0600`.

```json
{
  "codex-1": {"provider": "codex", "file": "codex-1/auth.json"},
  "codex-2": {"provider": "codex", "file": "codex-2/auth.json"},
  "claude-1": {"provider": "claude", "file": "claude-1/.credentials.json"},
  "gateway-1": {"provider": "custom", "file": "gateway-1/custom-credentials.json"}
}
```

- **Codex:** `auth.json` dengan token ChatGPT memakai endpoint Codex yang
  dirujuk [9RouterX](https://github.com/yanstd888/9routerx). Endpoint ini bukan
  API publik dan dapat berubah. Token yang dirotasi ditulis ke `auth.json`
  akun tersebut tanpa mengubah indeks atau file akun lain.
  Setelah pindah, jangan pakai sesi yang sama di CLI lama atau di beberapa ID.
  Jika token refresh ditolak permanen, login ulang dan impor kredensial baru.
  `OPENAI_API_KEY` atau `api_key` memakai Responses API dengan tagihan API.
  Untuk model tanpa reasoning, gunakan `awsched add-account ID codex MODEL off`.
  Untuk akun yang sudah terdaftar, set `accounts.effort` ke `off`.
  Rekaman OAuth yang sudah diterbitkan lewat [Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)
  juga dapat diimpor dan memakai Responses API dengan kuota ChatGPT.
- **Claude:** impor mempertahankan `claudeAiOauth` tetapi tidak memakai token
  itu untuk request. Integrasi [Claude Messages](https://code.claude.com/docs/en/legal-and-compliance#authentication-and-credential-use)
  membutuhkan key Claude Console (`api_key` atau `ANTHROPIC_API_KEY` di objek
  yang diimpor). Tagihan API terpisah dari kuota langganan. Tidak ada fallback
  otomatis ke key yang tidak Anda sediakan.

### Provider custom

Gunakan gateway yang kompatibel dengan OpenAI Chat Completions. Simpan alamat
dasar, model, dan API key di file JSON privat:

```json
{
  "base_url": "https://gateway.example/v1",
  "model": "nama-model",
  "api_key": "GANTI_DENGAN_API_KEY"
}
```

```sh
awsched add-account gateway-1 custom
awsched import-credentials gateway-1 < custom-credentials.json
```

Scheduler menambahkan `/chat/completions` ke `base_url` dan mengirim API key
sebagai Bearer token. Gunakan HTTPS kecuali endpoint berada di jaringan privat
yang Anda percayai. Redirect tidak diikuti. Untuk mengubah model atau key,
impor ulang JSON akun tersebut.

Akun lama dengan provider yang sudah dihapus tidak otomatis dikonversi.
Daftarkan akun custom baru dan nonaktifkan akun lama (`enabled=0` di tabel
`accounts`) agar riwayat akun lama tetap tersimpan.

## Migrasi

Hentikan scheduler lama, cadangkan volume, lalu gunakan image baru dengan
volume yang sama. Akun, pengaturan, dan riwayat di `state.db` tetap dipakai.
Saat `serve` pertama kali berjalan, objek `creds` dari indeks lama dipindahkan
ke file masing-masing akun yang didukung. Entri untuk provider yang sudah
dihapus tetap disimpan dalam indeks privat, tetapi tidak menghalangi migrasi akun
lain. Jika file tujuan sudah ada dan isinya berbeda, migrasi berhenti tanpa
menimpanya.

Jika kredensial lama hanya ada di volume `/data/acc/<id>/`, salin dulu dari
container lama yang sudah dihentikan, **sebelum mengganti container**. Jalankan
dari direktori Compose dan sesuaikan nama layanan dan ID:

```sh
docker compose stop scheduler
umask 077
backup=$(mktemp -d)
docker compose cp scheduler:/data/acc/codex-1/auth.json "$backup/codex-auth.json"
docker compose cp scheduler:/data/acc/claude-1/.credentials.json "$backup/claude-credentials.json"
```

Setelah konfigurasi Compose menunjuk ke image baru, impor kembali sebelum
menyalakan scheduler:

```sh
docker compose run --rm --no-deps -T scheduler import-credentials codex-1 < "$backup/codex-auth.json"
docker compose run --rm --no-deps -T scheduler import-credentials claude-1 < "$backup/claude-credentials.json"
docker compose up -d
```

Akun Claude dengan OAuth saja akan `unhealthy` sampai diberi API key atau
dinonaktifkan. Jika model lama tidak tersedia, perbarui kolom `model` pada tabel
`accounts` sebelum start.

## Pengaturan dan jaminan pengiriman

Environment mengisi nilai awal yang belum tersimpan: `SCHEDULE_TIMES`, `TZ`,
`CATCH_UP_SECONDS` (60), `REQUEST_TIMEOUT` (90), `CONCURRENCY` (6),
`START_STAGGER_SECONDS` (3), `PROMPT`, dan `EFFORT`. `DATA_DIR` menentukan
lokasi data (default `/data`). Pengaturan tersimpan tetap berlaku. Untuk
mengubahnya, hentikan scheduler, cadangkan `state.db`, lalu ubah tabel
`settings` dengan SQLite. Webhook opsional mengirim satu POST JSON
`{account,event,message,text}` ketika slot gagal atau terlewat, tanpa retry.
Prompt, status aktif, dan model bawaan akun Codex/Claude ada di tabel `accounts`.
Effort hanya berlaku untuk Codex. Model provider custom berasal dari JSON impor.

- Slot dapat dimulai selama jendela catch-up, termasuk setelah restart. Slot
  lama yang sudah dilacak dicatat terlewat dan tidak diulang.
- Claim disimpan ke SQLite (`synchronous=FULL`) sebelum inference. Slot yang
  diklaim tidak diulang walaupun proses mati sebelum menyimpan respons.
- Start tiap akun diacak hingga setengah jendela catch-up. Batas konkurensi
  bisa membuat akun di batch terakhir melewati jendela itu.
- Lock daemon mencegah dua scheduler memakai volume yang sama secara aktif.
  Perubahan jam mundur tidak mengulang slot. Perubahan jam jadwal atau zona
  waktu memulai ulang pelacakan, tanpa menghapus riwayat.
- Timeout mencakup refresh dan inference; respons HTTP dibatasi 1 MiB.
  Respons tanpa hasil akhir yang valid dianggap gagal.

`awsched healthcheck` membaca status slot dan kredensial lokal tanpa request
ke provider. Status `unhealthy` tidak dengan sendirinya memicu restart.
Riwayat 200 request terakhir per akun disimpan di `state.db`.

## Pengembangan

```sh
go vet ./... && go test ./...
```

Tes lokal tidak menggunakan akun atau kuota provider sungguhan.
