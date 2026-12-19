// Файл https_test.go — юнит-тесты TLS-конфигурации сервера (cmd/shortener).
// Проверяются: SAN-синхронизация по всем трём веткам (IP-литерал, домен,
// wildcard), дедупликация петличных имён, отказ на адресе без порта и
// криптографические свойства сертификата (тип ключа, срок, самоподписанность,
// назначение). Лог covered_names проверяется через zap-обсервер.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// mustTLSConfig — тестовая обёртка над buildTLSConfig: успех по умолчанию,
// ошибка прерывает тест. t.Helper — чтобы трассировки указывали на строки
// вызывающего теста, а не на эту функцию.
func mustTLSConfig(t *testing.T, addr string) *tls.Config {
	t.Helper()

	cfg, err := buildTLSConfig(addr, zap.NewNop())
	if err != nil {
		t.Fatalf("buildTLSConfig(%q): неожиданная ошибка: %v", addr, err)
	}
	return cfg
}

// leafOf разбирает DER-сертификат из конфига: почти каждому тесту нужно
// заглянуть внутрь x509.Certificate, а сам разбор — общая рутина.
func leafOf(t *testing.T, cfg *tls.Config) *x509.Certificate {
	t.Helper()

	if got := len(cfg.Certificates); got != 1 {
		t.Fatalf("число сертификатов в конфиге: got %d, want 1", got)
	}
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("парсинг сертификата: %v", err)
	}
	return leaf
}

func TestBuildTLSConfig_ErrorOnAddressWithoutPort(t *testing.T) {
	cases := []struct {
		name       string
		addr       string
		wantSubstr string
	}{
		{"порт без разделителя", "8080", "не содержит порт"},
		{"домен без порта", "example.com", "не содержит порт"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := buildTLSConfig(tc.addr, zap.NewNop())
			if err == nil {
				t.Fatalf("buildTLSConfig(%q): ожидалась ошибка, получен конфиг %v", tc.addr, cfg)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("текст ошибки %q не содержит %q", err.Error(), tc.wantSubstr)
			}
			if cfg != nil {
				t.Errorf("при ошибке конфиг должен быть nil, got %v", cfg)
			}
		})
	}
}

func TestBuildTLSConfig_SANSync(t *testing.T) {
	const (
		petDNS = "localhost"
		petIP4 = "127.0.0.1"
		petIP6 = "::1"
	)
	defaultIPs := []string{petIP4, petIP6}

	cases := []struct {
		name    string
		addr    string
		wantDNS []string // точный ожидаемый набор DNSNames
		wantIPs []string // точный ожидаемый набор IPAddresses (в виде строк)
	}{
		{
			name:    "пустой хост — дефолт без дополнений",
			addr:    ":8080",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
		{
			name:    "wildcard 0.0.0.0 — дефолт без дополнений",
			addr:    "0.0.0.0:8080",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
		{
			name:    "wildcard :: — дефолт без дополнений",
			addr:    "[::]:8443",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
		{
			name:    "новый IP-литерал добавляется в SAN",
			addr:    "127.0.0.2:8443",
			wantDNS: []string{petDNS},
			wantIPs: []string{petIP4, petIP6, "127.0.0.2"},
		},
		{
			name:    "петличный IPv4 не дублируется",
			addr:    "127.0.0.1:8443",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
		{
			name:    "петличный IPv6 не дублируется",
			addr:    "[::1]:8443",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
		{
			// Equal считает IPv4-mapped IPv6 эквивалентом IPv4 — дубликата нет.
			name:    "IPv4-mapped IPv6 распознаётся как петличный IPv4",
			addr:    "[::ffff:127.0.0.1]:8443",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
		{
			name:    "доменное имя попадает в DNSNames",
			addr:    "shortener.local:8080",
			wantDNS: []string{petDNS, "shortener.local"},
			wantIPs: defaultIPs,
		},
		{
			name:    "петличный домен localhost не дублируется",
			addr:    "localhost:8080",
			wantDNS: []string{petDNS},
			wantIPs: defaultIPs,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mustTLSConfig(t, tc.addr)
			leaf := leafOf(t, cfg)

			gotIPs := make([]string, 0, len(leaf.IPAddresses))
			for _, ip := range leaf.IPAddresses {
				gotIPs = append(gotIPs, ip.String())
			}

			if !slices.Equal(leaf.DNSNames, tc.wantDNS) {
				t.Errorf("DNSNames: got %v, want %v", leaf.DNSNames, tc.wantDNS)
			}
			if !slices.Equal(gotIPs, tc.wantIPs) {
				t.Errorf("IPAddresses: got %v, want %v", gotIPs, tc.wantIPs)
			}
		})
	}
}

func TestBuildTLSConfig_CertificateProperties(t *testing.T) {
	cfg := mustTLSConfig(t, ":8080")
	leaf := leafOf(t, cfg)

	if leaf.Subject.CommonName != "localhost" {
		t.Errorf("CN: got %q, want %q", leaf.Subject.CommonName, "localhost")
	}
	if !slices.Equal(leaf.Subject.Organization, []string{"url-shortener"}) {
		t.Errorf("Organization: got %v, want [url-shortener]", leaf.Subject.Organization)
	}
	if !bytes.Equal(leaf.RawIssuer, leaf.RawSubject) {
		t.Error("сертификат должен быть самоподписанным: issuer не совпадает с subject")
	}

	priv, ok := cfg.Certificates[0].PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatalf("ключ в конфиге: got %T, want *ecdsa.PrivateKey", cfg.Certificates[0].PrivateKey)
	}
	leafKey, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("ключ сертификата: got %T, want *ecdsa.PublicKey", leaf.PublicKey)
	}
	if leafKey.Curve != elliptic.P256() {
		t.Errorf("кривая ключа: got %v, want P-256", leafKey.Curve)
	}
	if !priv.PublicKey.Equal(leafKey) {
		t.Error("публичный ключ сертификата не совпадает с приватным ключом в конфиге")
	}

	if leaf.SerialNumber == nil || leaf.SerialNumber.Sign() <= 0 {
		t.Errorf("порядковый номер должен быть положительным, got %v", leaf.SerialNumber)
	}
	if leaf.KeyUsage != x509.KeyUsageDigitalSignature {
		t.Errorf("KeyUsage: got %v, want KeyUsageDigitalSignature", leaf.KeyUsage)
	}
	if !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Errorf("ExtKeyUsage: got %v, want [ExtKeyUsageServerAuth]", leaf.ExtKeyUsage)
	}
	if !leaf.BasicConstraintsValid {
		t.Error("BasicConstraintsValid: got false, want true")
	}

	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion: got %#x, want %#x", cfg.MinVersion, tls.VersionTLS12)
	}
}

func TestBuildTLSConfig_ValidityWindow(t *testing.T) {
	cfg := mustTLSConfig(t, ":8080")
	leaf := leafOf(t, cfg)

	// NotBefore и NotAfter берутся из двух независимых time.Now() —
	// реальный интервал чуть меньше certValidity. Допуск в минуту
	// покрывает задержку между вызовами с огромным запасом.
	if d := leaf.NotAfter.Sub(leaf.NotBefore); d > certValidity || d < certValidity-time.Minute {
		t.Errorf("срок действия: got %v, want ~%v", d, certValidity)
	}
	// Сертификат не должен считаться недействительным прямо сейчас.
	now := time.Now()
	if now.Before(leaf.NotBefore.Add(-time.Minute)) || now.After(leaf.NotAfter.Add(time.Minute)) {
		t.Errorf("окно действия %v..%v не покрывает текущее время %v", leaf.NotBefore, leaf.NotAfter, now)
	}
}

func TestBuildTLSConfig_LogsCoveredNames(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	if _, err := buildTLSConfig(":8080", zap.New(core)); err != nil {
		t.Fatalf("buildTLSConfig: неожиданная ошибка: %v", err)
	}

	entries := logs.FilterMessage("самоподписанный TLS-сертификат сгенерирован").All()
	if len(entries) != 1 {
		t.Fatalf("записей о сертификате: got %d, want 1", len(entries))
	}

	want := []string{"localhost", "127.0.0.1", "::1"}
	for _, f := range entries[0].Context {
		if f.Key != "covered_names" {
			continue
		}
		arr, ok := f.Interface.(zapcore.ArrayMarshaler)
		if !ok {
			t.Fatalf("поле covered_names: got %T, want zapcore.ArrayMarshaler", f.Interface)
		}
		var got []string
		if err := arr.MarshalLogArray(stringCollector{out: &got}); err != nil {
			t.Fatalf("маршалинг covered_names: %v", err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("covered_names: got %v, want %v", got, want)
		}
		return
	}
	t.Error("в записи лога нет поля covered_names")
}

// stringCollector собирает элементы строкового слайса из лог-поля.
// Встраивание ArrayEncoder без значения служит заглушкой: zap.Strings
// при маршалинге вызывает только AppendString, остальные методы
// интерфейса не задействуются.
type stringCollector struct {
	zapcore.ArrayEncoder
	out *[]string
}

func (c stringCollector) AppendString(s string) {
	*c.out = append(*c.out, s)
}
