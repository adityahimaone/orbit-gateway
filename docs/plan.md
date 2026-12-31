# Orbit Gateway: plan

Status: fase P0 sampai P4 sudah ditulis (31 Desember 2026). Belum dipakai dengan provider asli, jadi kriteria lulus di bagian 6 belum ada yang diukur selain RAM idle. Yang sengaja tidak dibuat: gambar/audio/video, routing lewat Jev (aturan `smart` dulu, sesuai bagian 4), dan edit URL atau API key provider dari web.

## 1. Tujuan

Satu endpoint untuk semua agent, fiturnya setara 9Router untuk hal yang dipakai sehari-hari, lalu melampauinya di tiga hal: bisa dipercaya saat provider bermasalah, biaya dan limit yang jelas, dan kendali dari Orbit.

Batas yang sudah diputuskan: provider memakai API key. Login langganan (Claude, Codex, Gemini, Copilot, Cursor, Kiro) tidak masuk.

Target (belum diukur, jadi kriteria lulus):

| | Target | Pembanding terukur |
|---|---|---|
| RAM idle | di bawah 40 MB | 9Router 140 MB, CLIProxyAPI 86 MB |
| RAM saat 20 stream paralel | di bawah 150 MB | 9Router 347 MB, CLIProxyAPI 160 MB |
| Tambahan latensi p50 tanpa terjemahan | di bawah 2 ms | |
| Cold start | di bawah 1 detik | |

Angka pembanding dari `ai-proxy/benchmark.md` (upstream tiruan, sekali jalan).

### Hasil ukur (31 Desember 2026)

Mesin pengembang 4 core, upstream tiruan di mesin yang sama, sekali jalan, 1000 request berurutan.

| | Hasil | Target |
|---|---|---|
| RAM idle | 26 MB | < 40 MB |
| RAM puncak, 20 stream paralel (`chat` / `messages`) | 34 / 37 MB | < 150 MB |
| Tambahan latensi p50 tanpa terjemahan | sekitar 0,5 ms | < 2 ms |
| Cold start | 17 ms | < 1 dtk |

Token saver (`compact`) pada output asli: log tes, daftar file, dan log server berkurang 0 sampai 1%. Satu diff 74 KB berkurang 12%, seluruhnya karena pemotongan di atas 64 KB. Penghematannya kecil, jadi tetap mati secara default.

## 2. Keputusan arsitektur

**Inti sendiri di Go, ditambah penerjemah format dari CLIProxyAPI sebagai library.**

Saran sebelumnya adalah proxy tanpa terjemahan. Dengan daftar fitur ini, saran itu tidak cukup: banyak model murah atau gratis hanya punya `chat/completions`, sedangkan Claude Code memakai `messages` dan Codex memakai `responses`. Combo lintas provider butuh terjemahan.

| Opsi | Untung | Rugi |
|---|---|---|
| **Inti sendiri + `sdk/translator` CLIProxyAPI** (saran) | routing, combo, akun, dan usage sesuai mau kita; terjemahan tidak ditulis dari nol | terikat ke library yang cepat berubah (v7 ke v8 sekitar 3 bulan), jadi versi dipin |
| Pakai CLIProxyAPI utuh | paling cepat jadi | combo berurutan belum dipastikan ada, usage tidak bawaan, membawa banyak kode login langganan |
| Semua dari nol | paling ramping | terjemahan tool call dan streaming adalah bagian paling rawan bug |
| Fork 9Router | fitur lengkap dari awal | tetap Node, tetap berat |

Sudah dicek: CLIProxyAPI v8.1.43 punya paket publik `sdk/translator/builtin`. Belum dicek: ukuran binary dan RAM kalau hanya paket itu yang dipakai. Ini tugas pertama Fase 0. Kalau hasilnya di atas target, kita tulis hanya dua arah yang dipakai (`messages` ke `chat`, `responses` ke `chat`).

Aturan jalur: kalau format tool sama dengan format provider, request diteruskan apa adanya. Terjemahan hanya jalan kalau beda.

```
Claude Code (messages) ─┐
Codex (responses)      ─┼─> orbit-gateway (VPS) ─> provider A, B, C
tool lain (chat)       ─┘         │  SQLite lokal
                                  │  push angka agregat
                                  v
                            Orbit (Worker + D1) ─> dashboard, notifikasi
```

- Berjalan sebagai proses sendiri di VPS (RAM 2 GB), tanpa Docker, di repo terpisah `orbit-gateway`.
- Alamat publik: `https://orbit.adityahimaone.space/v1` (diminta 31 Desember). Caranya di bawah.
- Worker tidak pernah membuka koneksi ke VPS. Perubahan config dari Orbit ditandatangani passkey lalu ditarik oleh agent, seperti editor `link.json`.
- Prompt dan jawaban tidak pernah dikirim ke Orbit dan secara default tidak disimpan.

### Alamat `/v1` di domain Orbit

1. Workers Route `orbit.adityahimaone.space/v1/*` dengan Worker "None". Route yang lebih spesifik menang atas `/*` milik Worker `orbit`, jadi `/v1` tidak lewat Worker.
2. Request diteruskan ke origin dari record DNS. Cloudflare Tunnel di VPS dengan aturan path `^/v1/` mengarah ke gateway. Belum dicek ke mana record DNS `orbit` sekarang mengarah.
3. Aplikasi Cloudflare Access untuk path `v1` dengan Service Auth (service token baru, khusus gateway). Gateway tetap memeriksa agent key.
4. Kalau ada tool yang tidak bisa mengirim header tambahan, pilihannya Bypass untuk `/v1` dengan agent key, rate limit, dan budget. Ini lebih lemah dan diputuskan terpisah.

Konsekuensi: `/v1` bisa dijangkau dari internet, prompt lewat Cloudflare, dan request yang diam terlalu lama diputus Cloudflare (pakai streaming). `/admin` tidak diberi route publik.

## 3. Feature gap terhadap 9Router 0.6.13

Daftar diambil dari route API dan halaman di paket npm-nya. P0 sampai P3 adalah urutan fase di bagian 6.

| Fitur 9Router | Orbit Gateway | Kapan |
|---|---|---|
| `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/models`, `count_tokens` | sama | P0 |
| Terjemahan format | lewat library, hanya kalau beda | P1 |
| 40+ provider bawaan | preset untuk yang dipakai + provider custom (OpenAI atau Anthropic compatible) | P0 |
| Combo: fallback, round-robin, fusion | fallback | P0 |
| | round-robin, sticky per sesi, termurah, tercepat | P1 |
| | fusion (tanya beberapa model lalu gabung) | P4 |
| Multi akun | banyak key per provider, bobot, cooldown per key | P1 |
| Usage: statistik, chart, log, detail request | ledger per request di VPS, chart di Orbit | P0 data, P2 UI |
| Harga dan estimasi biaya | tabel harga per model, bisa diedit, ditandai estimasi | P2 |
| Quota dan hitung mundur reset | limit harian/bulanan yang kita ketahui, plus saldo lewat API resmi (DeepSeek, OpenRouter) | P2 |
| API key untuk client | per agent, dengan scope model, budget, dan kill switch | P0 key, P3 budget |
| Dashboard web | modul Orbit, bukan dashboard kedua | P2 |
| Log console live | SSE lokal di gateway | P2 |
| Translator playground | "route explain": request ini akan ke mana dan kenapa | P2 |
| Basic chat untuk tes | tombol tes per provider dan per combo | P2 |
| Setup CLI tool (20+ tool) | `orbit-gateway connect claude|codex|opencode`, dengan backup dan undo | P1 |
| Token saver (RTK, Headroom, Caveman, Ponytail) | ringkas output tool, mati secara default, diukur dulu | P4 |
| Embeddings | | P4 |
| Gambar, TTS, STT, video, search, web fetch | tidak dibuat sampai ada kebutuhan | nanti |
| Login password, OIDC, SAML | Cloudflare Access dan passkey dari Orbit | tidak |
| Login langganan, MITM, proxy pools, deploy relay | | tidak |
| Tunnel | pakai Tailscale yang sudah ada | tidak |
| Export/import database | backup terjadwal, key tidak ikut plaintext | P2 |
| Auto update | rilis lewat CI, update manual | P1 |

## 4. Next level: pembeda yang kita bangun

1. **Failover yang jujur.** Pindah hanya sebelum byte pertama. Kalau stream putus di tengah, laporkan error, jangan sambung diam-diam. Circuit breaker per key, hormati `Retry-After`.
2. **Kelas data.** Tiap provider diberi label "boleh dilatih" atau "tidak". Agent key bisa dibatasi ke yang tidak. Ini penting karena sebagian model gratis memakai data untuk training, dan kode kantor tidak boleh ke sana. Memakai kode kantor di provider pribadi mungkin melanggar kebijakan perusahaan, jadi cek dulu.
3. **Budget keras.** Batas per agent per hari. Lewat batas berarti ditolak atau turun ke combo gratis, sesuai pilihanmu.
4. **Route explain dan dry run.** Lihat keputusan routing tanpa memanggil provider.
5. **Timeline kesehatan provider** di Orbit, dengan notifikasi saat key mati, saldo tipis, atau limit hampir habis.
6. **Tool MCP read-only:** agent bisa tanya "model mana yang masih punya jatah".
7. **Routing pintar (opsional).** Aturan dulu. Jev hanya dipertimbangkan kalau aturan tidak cukup, dengan confidence minimal 0.8. Ada biaya dan latensi tambahan, jadi diukur dulu.

## 5. Provider gratis: mana yang aman

| Provider | Lewat gateway? | Catatan |
|---|---|---|
| OpenCode Zen, model gratis | **Tidak** | Hanya bisa dipakai [dari dalam OpenCode](https://github.com/anomalyco/opencode/issues/59387). Request dari client lain ditolak. 9Router mengirim identitas `opencode/...` ke endpoint itu. Kita tidak akan menyamar. |
| OpenCode Zen, berbayar | Kemungkinan boleh | [Terms](https://opencode.ai/legal/terms-of-service) tidak menyebut proxy. Pakai internal sendiri saja. Dilarang banyak akun untuk mengakali limit. |
| Command Code, plan Go | **Tidak** | [Dokumen Go](https://commandcode.ai/docs/plans/go) melarang proxy, script, dan harness pihak ketiga. |
| Command Code, [Provider API](https://commandcode.ai/docs/provider) | Ya | Plan GOAT ke atas atau bayar per pakai. Ada model `:free` sampai 1000 request per hari selama masa gratis. Punya `chat`, `responses`, dan `messages`. Wajib header session id. [Satu akun per orang](https://commandcode.ai/terms), ban permanen kalau lebih. |
| OpenRouter `:free` | Ya, satu akun | [50 request per hari, atau 1000 kalau pernah beli 10 kredit](https://openrouter.ai/docs/faq). |
| DeepSeek (berbayar, murah) | Ya | Punya format OpenAI dan [Anthropic](https://api-docs.deepseek.com/). |
| Gemini free tier, Groq, Cerebras, NVIDIA NIM, Mistral | **Belum dicek** | Terms tiap provider dicek sebelum presetnya ditambahkan. |

Soal multi akun: gateway mendukung banyak key (misalnya pribadi dan proyek terpisah), tapi preset untuk OpenCode dan Command Code tidak menawarkan rotasi akun gratis, karena itu yang dilarang.

Limit dan status gratis sering berubah. Tabel ini perlu dicek ulang saat preset dibuat.

## 6. Fase

Setiap fase berhenti kalau kriterianya tidak lulus.

| Fase | Isi | Lulus kalau |
|---|---|---|
| **P0 Inti** (3 PR) | ukur library translator; passthrough tiga format; config provider; agent key; combo fallback; ledger SQLite; health | dua tool harianmu jalan seminggu tanpa 9Router, RAM sesuai target |
| **P1 Routing** (3 PR) | terjemahan; multi key; strategi combo; cooldown; `connect` untuk CLI | tes golden untuk tool call dan streaming lulus di tiap arah |
| **P2 Dashboard** (3 PR) | modul Orbit: usage, biaya, limit, health, notifikasi, route explain | angka cocok dengan tagihan provider dalam selisih yang bisa dijelaskan |
| **P3 Kendali** (2 PR) | edit provider dan combo dari Orbit dengan passkey; budget; kill switch; audit log | tes permission dan audit lulus |
| **P4 Ambisi** | token saver, fusion, embeddings, routing pintar, tool MCP | tiap fitur terbukti menghemat atau mempercepat dengan angka |

9Router tetap jalan sampai P0 lulus.

## 7. Sketsa data dan API

SQLite di VPS:

```
providers(id, name, format, base_url, data_policy, enabled)
keys(id, provider_id, label, secret_enc, weight, cooldown_until)
models(provider_id, name, alias, price_in, price_out)
combos(id, name, strategy)
combo_steps(combo_id, position, provider_id, model)
agent_keys(id, name, hash, allowed_combos, daily_budget, require_no_training, revoked_at)
requests(id, ts, agent_key_id, combo_id, provider_id, key_id, model,
         tokens_in, tokens_out, cost_est, status, ttfb_ms, total_ms, attempts)
audit(ts, actor, action, target)
```

- `secret_enc` dienkripsi dengan master key dari env file 0600 di VPS. Key tidak pernah muncul di log, error, atau Orbit.
- `requests` disimpan 30 hari, lalu diringkas per hari.
- Ke Orbit hanya dikirim agregat per jam. Ini menjaga limit tulis D1 gratis.

API: `/v1/*` untuk agent, `/admin/*` hanya localhost dan Tailscale (health, stats, explain, reload).

## 8. Risiko

| Risiko | Penanganan |
|---|---|
| Terjemahan merusak tool call | passthrough kalau bisa, tes golden, versi library dipin |
| Gateway mati, semua agent berhenti | systemd restart, dan 9Router atau provider langsung sebagai jalan manual |
| Provider gratis berubah atau hilang | gratis hanya di posisi fallback yang boleh gagal |
| Kebocoran key | enkripsi, redaksi log, admin tidak publik |
| Scope membesar | P4 tidak dimulai sebelum P2 dipakai |

## 9. Yang belum diketahui

1. Tool apa saja yang kamu arahkan ke 9Router? Default: Claude Code dan Codex.
2. Plan Command Code kamu Go atau yang lain? Default: Go, jadi tidak lewat gateway.
3. Repo terpisah `orbit-gateway`, seperti `orbit-browser`? Default: ya, supaya dependensinya tidak masuk ke repo Orbit.
