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
- [x] Gemini CLI ve opencode adaptörleri (v0.2.0), `import gemini` (v0.3.0)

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
- [x] **Proje geneli maliyet: 100k olayda 1,7 s** (olay başına ~12 µs JSON süzme). Çözüm: maliyet gözlemlerini de yazma anında türetmek
  (kullanım taşıyan olaylar + ayrıştırılamayan olaylar). Yük doğrulamasını önbelleğe almak tek başına yalnızca %21 kazandırıyor (ölçüldü), bu yüzden ayrı şema sürümüne değmez.
- [x] 1M olay ölçümü (v0.2.0)

### Faz 2 — Kayıpsız, bloklamayan ingest ✅ (Claude Code + Codex)
Ölçüm önce: hook gecikmesinin çoğu SQLite değil süreç başlatmaydı (boş Go 8,7 ms; mnemo +7 ms,
bunun 5,3 ms'si modernc libc'nin netdb init'i). Kabukla spool 33 ms tuttu (her harici süreç ~7 ms), elendi.
- [x] `mnemo-hook`: SQLite bağlamayan ikili; fsync + atomik rename + dizin fsync ile spool, sonra çıkış (0/1, stdout yok)
- [x] `mnemo drain`: flock ile tek aktarıcı, alınma sırasıyla, `spool_receipts` (şema v3) ile tam-bir-kez; yorumlanamayanlar `spool/failed/` + sebep
- [x] Kayıt zamanı = hook anı (aktarım anı değil); oturum başlangıç/bitişi de
- [x] `mnemo run` bitiş kaydından önce kuyruğun boşalmasını bekler; `doctor` birikimi gösterir
- [x] Testler: veritabanı kilitliyken 60 eşzamanlı hook + aktarıcılara tekrarlı SIGKILL → her olay tam bir kez (5/5 tekrar);
  commit sonrası/silme öncesi çökme; zehirli dosya karantinası; kilit sahibi ölünce kilidin bırakılması

| Gerçek hook komutu (80 çağrı) | Medyan | p90 | p99 |
|---|---|---|---|
| Eski: sh + mnemo hook | 34,7 ms | 50,9 ms | 58,7 ms |
| Yeni: sh + mnemo-hook | 25,9 ms | 29,1 ms | 30,3 ms |

- [x] Pi/omp TS eklentileri hâlâ `spawnSync mnemo ingest` kullanıyor → doğrudan spool dosyası yazsınlar (süreç başlatmadan)
- [ ] Spool için disk-dolu (ENOSPC) hata enjeksiyonu testi

### Faz 4 — Güvenlik ve kanıt bütünlüğü (büyük kısmı ✅)
- [x] Redaksiyon (varsayılan açık): 15 dedektör, yalnız etkilenen JSON string'i yeniden yazılıyor (diğer baytlar korunuyor),
  proje anahtarlı HMAC parmak izi, `event_redactions` defteri, `.mnemo/policy.json` (yanlış yazılmış alan reddediliyor)
- [x] Hassasiyet: bağlamsal dedektörler yalnızca "üretilmiş görünen" değerlerde; mevcut işaretler korunuyor (idempotent); 1,1M fuzz
- [x] Sırlar türetilmiş verilere de (eylem indeksi, FTS) ulaşmıyor
- [x] Hash zinciri (şema v4): proje kimliğine bağlı başlangıç, uzunluk önekli alanlar; göç mevcut olayları mühürlüyor
- [x] `mnemo verify`: değiştirme, silme, araya ekleme tespiti (6 saldırı senaryosu test edildi)
- [x] `mnemo checkpoint`: proje dışındaki Ed25519 anahtarla imzalı zincir başı; kısaltma ve yeniden kurulmuş zincir yakalanıyor;
  bozuk zincir imzalanmıyor; başka kullanıcının anahtarı güvenilmiyor
- [x] Yazma maliyeti değişmedi (~1 ms)
- [x] Kapsam (scope) manifestleri ağaç başını donduruyor; `report --scope` sonradan yeniden yazılmış kanıtı reddediyor
- [x] `mnemo prune` saklama politikası (yük silinir, Merkle günlüğü ve kanıtlar geçerli kalır)
- [ ] İsteğe bağlı payload şifreleme (bilinçli olarak ertelendi: disk şifrelemesi + maskeleme + prune daha iyi risk/maliyet)
- [ ] Mevcut (redaksiyon öncesi) olaylar için açık rıza ile `mnemo redact --existing` (zincir yeniden mühürlenerek, eski baş imzalı olarak saklanır)

### Faz 5 — Analiz motoru (çekirdek ✅)
- [x] Normalleştirme: kabuk ayrıştırma (tırnak, kaçış, `&& || ; |`, `2>&1`, `$(...)`), sarmalayıcılar (sudo/timeout/env),
  global değer bayrakları (`git -C`, `kubectl -n`…); aile (`Bash:go test`) ve argüman şekilli imza (`<path> <n> <url> <hex> <text>`)
- [x] `mnemo loops`: aynı ailede art arda açık hatalar + "sonunda ne işe yaradı"; bilinmeyen sonuç başarı sayılmıyor
- [x] `mnemo patterns`: oturumlar arası tekrar eden diziler (yeniden denemeler çökertilir, maksimal olmayanlar elenir), kanıt kimlikleriyle
- [x] `mnemo targets`: ağ programları + her yerde URL + url/host alanları; dosya adları host sayılmıyor;
  kapsam dosyası (host, `*.alan`, IP, CIDR; deny önce), `--fail-on-violation` → çıkış 5
- [x] Gerçek veride bulunan hata: maskelenmiş parolalı URL'ler `net/url` tarafından reddediliyordu → hedef gizleniyordu; elle authority ayrıştırma
- [x] Testler + fuzz (kabuk/hedef çıkarımı asla panik yapmıyor, yalnızca geçerli host üretiyor)
- [x] `mnemo import claude`: geçmiş transcript'leri hook olaylarıyla aynı biçimde içe aktarma (alt ajanlar, kullanım, maskeleme, zincir);
  canlı yakalanmışlar atlanır, tekrar aktarma yalnızca yenileri ekler, aktif oturumlar atlanır
- [x] Gerçek geçmişte (14 oturum, ~24k olay) doğrulandı ve bulunan sorunlar düzeltildi:
  redaksiyon 2 → 57 MB/s (tetikleyici pencereleri), aktarım 119 → 28 s, tekrar 58 → 1,1 s (hazır ifadeler, yazıcıda büyük önbellek,
  mmap yalnız okuyucularda), RFC3339 kesirli saniye sıralama hatası, patterns: aile düzeyi + periyodik/ilkel eleme
- [x] `mnemo diff`: LCS ile adım adım hizalama; eklenen/çıkan adımlar, düzelen/bozulan ortak adımlar
- [x] Algoritmik derinleştirme (2026-12-15): boşluklu kapalı PrefixSpan (kaba kuvvete karşı özellik testi), `mnemo errors`
  (şablon + MinHash LSH 128/32×4 + Jaccard ≥ 0,6 + union-find), `mnemo anomalies` (Iglewicz–Hoaglin dayanıklı z, zamansal yenilik),
  Hirschberg doğrusal bellekli LCS, hedeflerde gerçek TLD şartı (git ayar anahtarları ve Go seçicileri host sayılmıyor)
- [x] Kararlı SQL view'ları (`v_actions`, `v_events`, `v_usage`, `v_sessions`; v0.3.0)

### Faz 6 — Arayüz ve dışa aktarma (web arayüzü ✅)
- [x] `mnemo ui`: gömülü, bağımlılıksız, salt-okunur yerel web arayüzü (oturumlar, özet+maliyet, zaman çizelgesi,
  eylem arama+detay, takılmalar, kalıplar, hedefler, zincir durumu), `#s=…&t=…` derin bağlantılar
- [x] Güvenlik: yalnız loopback, çalıştırma başına rastgele belirteç, Host başlığı denetimi (DNS rebinding), nonce tabanlı CSP,
  yalnız GET, veriler yalnızca textContent ile (XSS yüzeyi yok); testlerle doğrulandı
- [x] Başsız Chrome ile görsel doğrulama iki hatayı yakaladı (derin bağlantı çizilmiyordu; boş sonuçlar JSON'da null)
- [ ] `mnemo tui` (terminal arayüzü)
- [x] OpenTelemetry (GenAI semantic conventions) ve JSONL dışa aktarma; `verify-export` çevrimdışı doğrulama
- [x] `mnemo mcp`: 13 salt-okunur araçlı MCP sunucusu; gerçek Claude Code istemcisiyle doğrulandı

### Faz 7 — Dağıtım (hazır, yayın onayı bekliyor)
- [x] `mnemo version`: ldflags veya Go'nun gömdüğü modül/VCS bilgisi
- [x] GoReleaser: CGO'suz, macOS+Linux × amd64+arm64, iki ikili tek arşivde, checksum, SBOM (syft), cosign anahtarsız imza
- [x] Yeniden üretilebilir: iki ayrı derlemede 8/8 ikili bit bit aynı (doğrulandı); Linux ikilisi Alpine'de uçtan uca çalıştırıldı
- [x] Etiketle tetiklenen sürüm iş akışı (testler sürümden önce koşar); CI'da yapılandırma kontrolü
- [x] Kapsama kapısı (mandal): toplam %85,3 → taban %85
- [x] İlk etiket `v0.1.0`: sürüm iş akışı başarılı, checksum ve ikili yerelde doğrulandı
- [x] Homebrew tap: `brew install zencefilefendi/tap/mnemosyne`, formül `scripts/update-tap.sh` ile imzalı checksum dosyasından üretiliyor

Uygulama sırası: 0 → 3 → 1 → 2 → 4 → 5 → 6 → 7 (0, 3, 2 tamam; 1 büyük ölçüde)

### Şeffaflık günlüğü (şema v5) ✅
- [x] RFC 6962/9162 Merkle günlüğü: yaprak = proje + değişmez alanlar + yük SHA-256'sı; kompakt sınır ile O(log n) ekleme
- [x] İmzalı ağaç başları; kısaltma ve yeniden yazılmış geçmiş yakalanıyor; dahil olma ve tutarlılık kanıtları (`prove`, `verify-proof`)
- [x] v4 → v5 göçü eski zinciri önce doğruluyor; bozuk geçmişi yeni günlüğe taşımıyor
- [x] Maliyet gözlemleri yazma anında: proje maliyeti 100k araç + 25k yanıt olayında 443 → 111 ms (hedef < 100 ms'ye yakın)
- [x] pi/omp doğrudan kuyruğa yazıyor: olay başına 16 → 7 ms (macOS F_FULLFSYNC), diğer sistemlerde < 1 ms

### v0.2.0 ✅
- [x] Proje maliyeti < 100 ms (100k araç + 25k yanıt): 91–94 ms, 67 MB (şema 6, yerinde ayrıştırma, önceden boyutlandırma)
- [x] ~1M olay ölçek testi; yaygın aramada seçiciliğe göre plan (595 ms → sayfa dolunca durur)
- [x] Arayüz: Hatalar ve Aykırı yürütmeler sekmeleri; aykırılık puanında özellik ölçeği tabanı
- [x] Gemini CLI adaptörü (sıralı çağrı eşleme, kayıt dosyasından kullanım, canlı hook teslimatı doğrulandı)
- [x] opencode eklentisi (hata durumundan başarısızlıklar, opencode muhasebesiyle kullanım)
- [x] Gemini fiyatları kataloğa (resmî fiyat sayfasından, kaynak ve tarihle; 2027-01-01 değişikliği planlı)
- [~] Proje maliyetini artımlı toplamlarla sabit süreye indirmek: **bilinçli olarak yapılmadı.** Fiyat seçimi rapor anında
  (katalog, --pricing dosyası, değerleme zamanı, bağlam kademeleri) yapılıyor; doğru artımlı toplamlar her seçim için ayrı
  önhesap gerektirir ve okuyucular veritabanını değiştirmez. Maliyet yanıt sayısıyla doğrusal (~4 µs/yanıt, 1M olayda ~0,8 s);
  yürütme kapsamlı raporlar zaten hızlı.

### v0.4.1: kod incelemesi ✅
- [x] v0.1.0 → v0.4.0 incelemesi: 8 bulgu (Gemini eşleştirme kayması, view uyumluluğu, MCP dosya okutma, Codex fiyatları,
  Codex alt ajanları, tap imza zorunluluğu, opencode sınırsız küme, Codex ilk satır), hepsi testle düzeltildi
- [x] Rekor'a canlı tanık denemesi: kayıt 4431621656 kabul edildi, SET doğrulandı (atılacak anahtarla)
