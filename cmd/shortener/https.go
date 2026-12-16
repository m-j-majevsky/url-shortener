// Файл https.go — TLS-конфигурация сервера. Поддержка HTTPS включается
// флагом -s или переменной ENABLE_HTTPS (см. internal/config). Сертификат
// самоподписанный и генерируется в памяти при каждом старте: файлы
// сертификатов не нужны, а клиент обязан подтвердить доверие вручную
// (браузер — принять предупреждение, curl — флаг -k/--insecure).
// Путь к «настоящим» сертификатам для продакшена с реальным доменом —
// golang.org/x/crypto/acme/autocert (см. README, раздел про HTTPS).
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"slices"
	"time"

	"go.uber.org/zap"
)

// certValidity — срок жизни самоподписанного сертификата. Он генерируется
// заново при каждом старте процесса, поэтому длительный срок не нужен:
// сутки покрывают локальную разработку и приёмку с запасом.
const certValidity = 24 * time.Hour

// wildcardHosts — значения хоста, не задающие конкретного имени сервера.
// Сюда попадают только строки, которые net.ParseIP не распознаёт как адрес.
// Неопределённые IP-адреса «все интерфейсы» (0.0.0.0, :: и их варианты)
// распознаются семантически — через net.IP.IsUnspecified в SAN-синхронизации.
var wildcardHosts = map[string]bool{
	"": true, // ":8080" — хост не задан
}

// buildTLSConfig собирает tls.Config для запуска сервера в режиме HTTPS:
// генерирует самоподписанный сертификат (ecdsa P-256) и возвращает
// конфигурацию с минимальной версией TLS 1.2. Ошибки возвращаются
// вызывающему — решение о завершении процесса (Fatal) принимает main.
//
// SAN-записи сертификата синхронизируются с адресом сервера из конфига:
//   - IP-литерал в адресе (например, "127.0.0.1:8443") попадает в IPAddresses —
//     сертификат валиден для https://127.0.0.1:8443;
//   - доменное имя (например, "shortener.local:8080") попадает в DNSNames;
//   - пустой хост или wildcard — полный набор по умолчанию (см. ниже).
//
// Петличные имена (localhost, 127.0.0.1, ::1) включаются всегда как
// страховка: они не мешают остальным SAN, зато покрывают заходы через
// localhost даже при нестандартном адресе в конфиге.
//
// Порт в сертификат не входит: клиент сверяет сертификат с именем/IP из
// URL, а порт в этой сверке не участвует, поэтому один сертификат валиден
// для любого порта.
func buildTLSConfig(serverAddr string, logger *zap.Logger) (*tls.Config, error) {
	host, _, err := net.SplitHostPort(serverAddr)
	if err != nil {
		return nil, fmt.Errorf("адрес сервера %q не содержит порт: %w", serverAddr, err)
	}

	dnsNames := []string{"localhost"}
	ipAddresses := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}

	if ip := net.ParseIP(host); ip != nil {
		// Хост — IP-литерал: добавляем в SAN, если его там ещё нет.
		// ip.Equal сравнивает с учётом IPv4/IPv6-эквивалентности.
		// Неопределённые адреса («все интерфейсы»: 0.0.0.0, :: и их
		// варианты) пропускаем — они не говорят, по какому имени клиент
		// будет подключаться, поэтому SAN остаётся петличным набором.
		if !ip.IsUnspecified() && !slices.ContainsFunc(ipAddresses, ip.Equal) {
			ipAddresses = append(ipAddresses, ip)
		}
	} else if !wildcardHosts[host] && !slices.Contains(dnsNames, host) {
		// Хост — доменное имя, не совпадающее с петличным набором.
		dnsNames = append(dnsNames, host)
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("генерация ключа сертификата: %w", err)
	}

	// Порядковый номер — случайный до 128 бит: требование x509 (положительный)
	// и распространённая практика против свёртки сертификатов по serial.
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("генерация серийного номера сертификата: %w", err)
	}

	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"url-shortener"},
			CommonName:   dnsNames[0],
		},
		NotBefore:             now,
		NotAfter:              now.Add(certValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddresses,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("создание самоподписанного сертификата: %w", err)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{
			{Certificate: [][]byte{derBytes}, PrivateKey: priv},
		},
		MinVersion: tls.VersionTLS12,
	}

	covered := slices.Clone(dnsNames)
	for _, ip := range ipAddresses {
		covered = append(covered, ip.String())
	}
	logger.Info("самоподписанный TLS-сертификат сгенерирован",
		zap.Strings("covered_names", covered),
		zap.String("event", "building TLS config"))

	return tlsCfg, nil
}
