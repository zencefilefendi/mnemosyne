# Mnemosyne Yol Haritası

## Kalite çıtaları (her değişiklik için)

- Sıfır olay kaybı: recorder çökse, disk dolsa bile olay ya yazılır ya da yerel kuyrukta bekler.
- Ajana gecikme yok: adaptör içi p99 < 2 ms.
- Doğrulanabilir kanıt: her olay hash zincirinde; scope'lar imzalı.
- Ölçek: 1M olayda `actions --search` < 100 ms, `summary` < 200 ms.
- Kapı: `go test -race`, `go vet`, `staticcheck`, `govulncheck`, gofmt, Node adapter testleri, fuzz korpusu, benchmark regresyonu ≤ %10.

## Başlangıç ölçümleri (2026-12-15, Apple Silicon)

| Ölçüm | Değer |
|---|---|
| Ingest (süreç başına olay) | ~20 ms/olay |
| `actions --search`, 100k olay | 6,4 s |
| `summary`, 100k olay | 10,6 s |
| `doctor`, 100k olay | 0,9 s |
| Test kapsaması | store %84, cli %75, adapters %73, scopes %66, cost/outcomes %95 |

## Kararlar

- **Ad:** Mnemosyne; CLI `mnemo`, veri dizini `.mnemo/`, ortam değişkenleri `MNEMO_*`.
- **Sır maskeleme varsayılan AÇIK** olacak (Faz 4). Ham kayıt yalnızca açık politika ile.
  Maskelenen değerler proje anahtarlı HMAC parmak iziyle saklanır; eşitlik sorgulanabilir, değer geri çıkarılamaz.
- Upstream `atel` ile veri uyumluluğu hedeflenmez; şema v2'den itibaren kendi göç zincirimiz.

## Fazlar

### Faz 0 — Altyapı ✅ (başlatıldı)
- [x] Git, upstream taban commit'i, yeniden adlandırma
- [x] CI tanımı: race, vet, staticcheck, govulncheck, gofmt, Node 24 adapter testleri (Linux + macOS)
- [x] Ölçek benchmark'ı: `go test -run ^$ -bench QueriesAtScale ./internal/store` (10k olay: arama 450 ms, özet 1,02 s; doğrusal büyüyor)
- [ ] 1M olay sentetik veri üreticisi (Faz 1 ile)
- [x] Fuzz: `Normalize`, hook temizleme (idempotans + sahiplik), fiyat kataloğu, ondalık round-trip, kanıt projeksiyonu
- [ ] Fuzz: outcomes JSON pointer, Codex JSONL akışı
- [x] Yerel kalite kapısı `scripts/check.sh` (CI ile aynı adımlar)
- [x] Go toolchain 1.27.5'e sabitlendi (GO-2026-7038)

### Faz 3 — Claude Code adaptörü ✅
- [x] `.claude/settings.local.json` hook'ları (11 olay; gerçek Claude Code 2.1.347 verisiyle doğrulandı), `.gitignore` kaydı, `mnemo run -- claude`
- [x] Kaydedici hatası asla çıkış kodu 2 vermiyor (Claude Code'da 2 = aracı engelle)
- [x] Transcript'ten yanıt başına token kullanımı: imleçli artımlı okuma, içerik kopyalanmıyor, aynı oturumun tüm yürütmeleri arasında mesaj kimliğiyle tekilleştirme
- [x] Eylemler: `claude_hook` kanalı, `PostToolUseFailure` → tool_error, `duration_ms`
- [x] Anthropic fiyat kataloğu (resmî sayfa, 2026-12-15) + 5 dk / 1 saat önbellek yazma ayrımı; Haiku 5.5 100k kademesi
- [x] Fast mode, ABD bölgesi, web araması, priority tier, fallback kredisi: fiyatlanmıyor ama açıkça raporlanıyor
- [ ] Genel adaptör spesifikasyonu (Gemini CLI, opencode…)

### Faz 1 — Depolama ve ölçek (1. kısım ✅)
- [x] Profil: sorgu süresinin 2/3'ü geçici tabloların diske taşmasıydı → `temp_store=MEMORY`
- [x] Şema v2: `action_observations` (gözlem yazma anında, aynı işlemde türetiliyor) + FTS5 trigram arama indeksi
- [x] Sürümlü göç: ilk yazan süreç `.mnemo/backups/` altına yedek alıp v1→v2 yükseltiyor; okuyucular eski şemayı değiştirmiyor, `mnemo migrate`
- [x] Sorgular önce aday kimlikleri indeksten seçiyor, yalnızca sayfadaki eylemleri birleştiriyor; kesin filtreler değişmedi
- [x] Doğruluk: artımlı tablo = tek seferde yeniden kurulmuş tablo (denklik testi), 744 satırlık eylem test paketi değişmeden geçiyor
- [x] Yazma maliyeti oturum boyutundan bağımsız (100 → 5.000 olay: 0,99 → 1,04 ms)

| 100.000 olay | Önce | Sonra |
|---|---|---|
| Nadir arama | 6,4 s | 0,98 ms |
| Yaygın arama (1/6 eşleşme) | 6,4 s | 96 ms |
| İlk / derin / oturum sayfası | — | 3,8–4,4 ms |
| Araç filtresi | — | 13 ms |

Ölçüm: `MNEMO_BENCH_EVENTS=100000 go test -run '^$' -bench ActionSearchLarge ./internal/store`

- [x] Bellek eşlemeli okuma (`mmap_size`): sayfa başına `pread` sistem çağrısı kalktı (10k aramada 15 → 8 ms)
- [x] Özet artık zaman çizelgesini yalnızca `--previews` ile kuruyor (girişli/girişsiz toplamların eşitliği testli)
- [x] Oturum özeti 100k olaylı projede, 2.000 olaylık oturum için: 231 ms (oturum boyutuyla doğrusal, proje boyutundan bağımsız)
- [ ] **Proje geneli maliyet: 100k olayda 1,7 s** (olay başına ~12 µs JSON süzme). Çözüm: maliyet gözlemlerini de yazma anında türetmek
  (kullanım taşıyan olaylar + ayrıştırılamayan olaylar). Yük doğrulamasını önbelleğe almak tek başına yalnızca %21 kazandırıyor (ölçüldü), bu yüzden ayrı şema sürümüne değmez.
- [ ] 1M olay ölçümü

### Faz 2 — Kayıpsız, bloklamayan ingest
- Proje başına `mnemo` daemon (Unix socket), grup commit
- Adaptörlerde fire-and-forget + daemon yoksa append-only yerel kuyruk (spool) ve yeniden oynatma
- Hata enjeksiyonu testleri (kill -9, ENOSPC, yarım yazım)

### Faz 4 — Güvenlik ve kanıt bütünlüğü
- Maskeleme motoru (kural + entropi + bilinen anahtar formatları), `.mnemo/policy.toml`
- Olay hash zinciri + `mnemo verify`; ed25519 imzalı scope/checkpoint
- İsteğe bağlı payload şifreleme (age, anahtar Keychain'de); `mnemo prune` saklama politikası

### Faz 5 — Analiz motoru
- `mnemo loops`: tekrarlanan başarısız araç kullanımı
- `mnemo patterns`: oturumlar arası tekrar eden eylem dizileri → deterministik araç önerileri
- `mnemo targets`: komutlardan host/IP/URL/yol çıkarımı ve kapsam (rules of engagement) ihlali tespiti
- `mnemo diff`: iki oturumun eylem bazında karşılaştırması
- Kararlı SQL view'ları (`v_actions`, `v_usage`) resmi sorgu API'si olarak

### Faz 6 — Arayüz ve dışa aktarma
- `mnemo tui`, salt-okunur yerel web arayüzü
- OpenTelemetry (GenAI semantic conventions) ve JSONL export

### Faz 7 — Dağıtım
- goreleaser, imzalı binary, SBOM, Homebrew tap, tekrarlanabilir build
- Paket başına ≥ %85 kapsama

Uygulama sırası: 0 → 3 → 1 → 2 → 4 → 5 → 6 → 7
