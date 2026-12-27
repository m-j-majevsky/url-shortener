package handler

import (
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/m-j-majevsky/url-shortener/internal/auth"
)

// responseContentTypeMiddleware устанавливает заголовок Content-Type ответа:
// текстовый API отвечает text/plain, JSON API — application/json.
func responseContentTypeMiddleware(next http.Handler, ct string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ContentType, ct)
		next.ServeHTTP(w, r)
	})
}

// gzipWriterPool — пул gzip.Writer. Создание писателя аллоцирует ~0,8 МБ
// внутренних буферов компрессора flate (hashHead/hashPrev), поэтому раньше
// каждый сжимаемый ответ платил эту цену заново. Reset гарантирует
// эквивалентность NewWriter, что делает переиспользование безопасным.
// Писатель извлекается лениво — при первом сжатом Write: на ответах без
// сжатия (ошибки, 204/304) пул не задействуется вовсе.
var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(nil)
	},
}

// compressWriter реализует интерфейс http.ResponseWriter и позволяет прозрачно для сервера
// сжимать передаваемые данные и выставлять правильные HTTP-заголовки
type compressWriter struct {
	w           http.ResponseWriter
	zw          *gzip.Writer // nil, пока сжатие не потребовалось; извлекается из пула при первом сжатом Write
	wroteHeader bool
	gzipOn      bool // gzip применён: тело пишется в zw и объявлено заголовком Content-Encoding
}

// newCompressWriter оборачивает http.ResponseWriter в сжимающую обёртку.
func newCompressWriter(w http.ResponseWriter) *compressWriter {
	return &compressWriter{w: w}
}

// Header делегирует заголовки оригинальному writer'у, чтобы хендлеры
// видели и меняли общую таблицу заголовков ответа.
func (c *compressWriter) Header() http.Header {
	return c.w.Header()
}

// Write пишет тело в gzip.Writer, если gzip применён (gzipOn),
// иначе — напрямую в оригинальный writer. При первом вызове
// неявно отправляет заголовок ответа (по умолчанию 200 OK).
func (c *compressWriter) Write(p []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}

	// Тело пишем в gzip.Writer только если заголовок Content-Encoding выставлен;
	// иначе — напрямую в оригинальный writer: ответ остаётся несжатым.
	if c.gzipOn {
		if c.zw == nil {
			// Ленивая инициализация: писатель извлекается из пула только
			// когда сжатие действительно началось.
			c.zw = gzipWriterPool.Get().(*gzip.Writer)
			c.zw.Reset(c.w)
		}
		return c.zw.Write(p)
	}
	return c.w.Write(p)
}

// WriteHeader отправляет код ответа и при необходимости включает gzip:
// заголовок Content-Encoding выставляется только для успешных ответов
// с телом; у 204/304 и ошибок тело уходит несжатым.
func (c *compressWriter) WriteHeader(statusCode int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true

	// Gzip применяется только к успешным ответам с телом (< 300).
	// Для ответов без тела (204 No Content, 304 Not Modified) gzip не применяется:
	// закрытие gzip.Writer записало бы в пустой ответ gzip-заголовок и футер.
	// Тела ошибок (>= 300) отправляются несжатыми: без заголовка Content-Encoding
	// клиент читает текст ошибки напрямую, без распаковки.
	if statusCode != http.StatusNoContent && statusCode != http.StatusNotModified && statusCode < 300 {
		c.gzipOn = true
		c.w.Header().Set("Content-Encoding", "gzip")
	}

	c.w.WriteHeader(statusCode)
}

// Close закрывает gzip.Writer и досылает все данные из буфера,
// если gzip был применён к ответу.
func (c *compressWriter) Close() error {
	if c.zw == nil {
		// Gzip не потребовался (ошибка, ответ без тела или без единого Write):
		// писатель из пула не извлекался — возвращать нечего.
		return nil
	}
	err := c.zw.Close()
	// Reset(nil) разрывает ссылку на ResponseWriter, иначе пул удерживал бы
	// ответ вместе с буферами; после Reset писатель пригоден к переиспользованию.
	c.zw.Reset(nil)
	gzipWriterPool.Put(c.zw)
	c.zw = nil // защита от повторного Close
	return err
}

// compressReader реализует интерфейс io.ReadCloser и позволяет прозрачно для сервера
// декомпрессировать получаемые от клиента данные
type compressReader struct {
	r  io.ReadCloser
	zr *gzip.Reader
}

// newCompressReader оборачивает тело запроса в распаковывающую обёртку.
// Возвращает ошибку, если тело клиента не является корректным gzip-потоком.
func newCompressReader(r io.ReadCloser) (*compressReader, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}

	return &compressReader{
		r:  r,
		zr: zr,
	}, nil
}

// Read читает распакованные данные из gzip.Reader.
func (c *compressReader) Read(p []byte) (n int, err error) {
	return c.zr.Read(p)
}

// Close закрывает gzip.Reader и исходное тело запроса.
func (c *compressReader) Close() error {
	if err := c.r.Close(); err != nil {
		return err
	}
	return c.zr.Close()
}

// GzipMiddleware прозрачно сжимает ответы и распаковывает запросы.
// Действует только для запросов с Content-Type text/plain или application/json:
// для прочих тело запроса не распаковывается, а ответы уходят без сжатия.
//
// Конструкторная форма (принимает логгер, возвращает middleware) выбрана,
// потому что chi требует ровно func(http.Handler) http.Handler для Use,
// а ошибки флаша gzip-буфера надо куда-то логировать.
func GzipMiddleware(log *zap.Logger) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// middleware используется только для разрешенных значений Content-Type запроса
			if !isValidRequestContentType(r.Header.Get(ContentType)) {
				h.ServeHTTP(w, r)
				return
			}

			// по умолчанию устанавливаем оригинальный http.ResponseWriter как тот,
			// который будем передавать следующей функции
			ow := w

			// проверяем, что клиент умеет получать от сервера сжатые данные в формате gzip
			acceptEncoding := r.Header.Get("Accept-Encoding")
			supportsGzip := strings.Contains(acceptEncoding, "gzip")

			if supportsGzip {
				// оборачиваем оригинальный http.ResponseWriter новым с поддержкой сжатия
				cw := newCompressWriter(w)
				// меняем оригинальный http.ResponseWriter на новый
				ow = cw
				// не забываем отправить клиенту все сжатые данные после завершения middleware.
				// Close флашит gzip-буфер: ошибка значит, что хвост сжатого ответа
				// мог не дойти до клиента — важно зафиксировать.
				defer func() {
					if cerr := cw.Close(); cerr != nil {
						log.Error("ошибка флаша gzip-ответа: хвост данных мог не дойти до клиента", zap.Error(cerr))
					}
				}()
			}

			// проверяем, что клиент отправил серверу сжатые данные в формате gzip
			contentEncoding := r.Header.Get("Content-Encoding")
			sendsGzip := strings.Contains(contentEncoding, "gzip")
			if sendsGzip {
				// оборачиваем тело запроса в io.Reader с поддержкой декомпрессии
				cr, err := newCompressReader(r.Body)
				if err != nil {
					// Невалидное gzip-тело — ошибка клиента, а не сервера.
					http.Error(w, "тело запроса не является корректным gzip-потоком", http.StatusBadRequest)
					return
				}
				// меняем тело запроса на новое
				r.Body = cr
				// Тело уже полностью прочитано обработчиком; ошибка закрытия reader
				// не имеет последствий — осознанный игнор.
				defer func() { _ = cr.Close() }()
			}

			// передаём управление хендлеру
			h.ServeHTTP(ow, r)
		})
	}
}

// isValidRequestContentType проверяет, поддерживается ли Content-Type запроса
// middleware сжатия.
func isValidRequestContentType(ct string) bool {
	return ct == TextPlain || ct == AppJSON
}

// Функциональность установки-извлечения cookie с ID пользователя

// CookieMiddleware возвращает middleware аутентификации по cookie с ID пользователя.
// При отсутствии или невалидности cookie создаёт нового пользователя через
// UserRegistrator и ставит cookie с JWT; валидная cookie с пустым ID — 401.
func CookieMiddleware(log *zap.Logger, users UserRegistrator, params UserCookieParams) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var userID string
			var setNewCookie bool

			cookie, err := r.Cookie(params.UserCookieName)
			if err != nil {
				// Cookie не найдена; требуется выдача токена
				setNewCookie = true
			} else { // err == nil
				var parsingErr error
				userID, parsingErr = auth.ParseUserIDJWT(cookie.Value, params.SigningKey)
				if parsingErr != nil {
					// Ошибки парсинга и дешифровки воспринимаем как указание на невалидность токена,
					// что требует выдачи нового
					setNewCookie = true
				} else { // parsingErr == nil
					if userID == "" {
						// Если кука присутствует в запросе, но не содержит ID пользователя,
						// так как она пуста, то возвращаем HTTP-статус 401 Unauthorized
						w.WriteHeader(http.StatusUnauthorized)
						return
					}

					// setNewCookie остался false, userID не пуст
				}
			}

			if setNewCookie {
				userID, err = users.CreateUser(r.Context())
				if err != nil {
					log.Error("ошибка создания пользователя", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				responseCookieValue, err := auth.GenerateUserIDJWT(userID, params.UserCookieTTL, params.SigningKey)
				if err != nil {
					log.Error("ошибка шифрования JWT", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				http.SetCookie(w, &http.Cookie{
					Name:     params.UserCookieName,
					Value:    responseCookieValue,
					Path:     "/",
					Expires:  time.Now().Add(params.UserCookieTTL),
					HttpOnly: true,         // Устанавливаем HttpOnly как рекомендацию по безопасности
					Secure:   r.TLS != nil, // Устанавливаем Secure только для HTTPS
					SameSite: http.SameSiteStrictMode,
				})
			} else { // setNewCookie == false
				// userID содержит непустое значение. Проверим его
				found, err := users.CheckUserExists(r.Context(), userID)
				if err != nil {
					log.Error("ошибка проверки пользователя в хранилище", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if !found {
					// Если кука присутствует в запросе, но не содержит ID пользователя,
					// то возвращаем HTTP-статус 401 Unauthorized
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
			}

			next.ServeHTTP(w, r.WithContext(auth.WithUserID(r.Context(), userID)))
		})
	}
}

// Ограничение доступа к внутреннему API

// realIPHeader — HTTP-заголовок с IP-адресом клиента.
const realIPHeader = "X-Real-IP"

// TrustedSubnetMiddleware возвращает middleware ограничения доступа к
// внутренним эндпоинтам. Доступ даётся запросу, прошедшему оба барьера:
//
//  1. фактический отправитель запроса (r.RemoteAddr) принадлежит списку
//     доверенных прокси proxies;
//  2. клиентский IP из заголовка X-Real-IP принадлежит доверенной подсети
//     subnet — семантика прежнего единственного параметра.
//
// Правило fail-closed на всех уровнях: не задан любой из списков
// (proxies пуст или subnet == nil), RemoteAddr не разобрался, заголовок
// отсутствует или не является IP-адресом, адрес вне подсети — запрос
// получает 403 Forbidden. Проверка принадлежности — net.IPNet.Contains:
// работает и для IPv4, и для IPv6 адресов и подсетей.
//
// Инвариант пары (оба списка заданы или оба не заданы) гарантируется
// конфигом. Проверки незаданных списков ниже сохранены как защита в глубину.
//
// Каждый отказ фиксируется записью уровня Debug с причиной, значением
// заголовка X-Real-IP и фактическим адресом отправителя (remote_addr).
// Барьеры проверяются по порядку; причина в логе соответствует первому
// сработавшему барьеру.
func TrustedSubnetMiddleware(log *zap.Logger, proxies []*net.IPNet, subnet *net.IPNet) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// RemoteAddr — "host:port"; разбирается только хост-часть.
			// Не разобравшийся адрес не пропускается:
			// ParseIP вернёт nil и сработает отказ.
			remoteHost, _, _ := net.SplitHostPort(r.RemoteAddr)
			remoteIP := net.ParseIP(remoteHost)

			fail := func(reason string) {
				log.Debug("доступ к внутреннему API запрещён",
					zap.String("real_ip", r.Header.Get(realIPHeader)),
					zap.String("remote_addr", r.RemoteAddr),
					zap.String("reason", reason),
				)
				http.Error(w, "доступ запрещён", http.StatusForbidden)
			}

			// Барьер 1: верить заголовку можно только запросам от доверенных
			// прокси; без списка или с не разобравшимся RemoteAddr — отказ.
			if len(proxies) == 0 {
				fail("список доверенных прокси не задан")
				return
			}
			if remoteIP == nil {
				fail("адрес отправителя не разобран")
				return
			}
			fromProxy := false
			for _, proxy := range proxies {
				if proxy.Contains(remoteIP) {
					fromProxy = true
					break
				}
			}
			if !fromProxy {
				fail("запрос не от доверенного прокси")
				return
			}

			// Барьер 2: клиентский IP из заголовка — в доверенной подсети.
			ip := net.ParseIP(r.Header.Get(realIPHeader))
			if subnet == nil || ip == nil || !subnet.Contains(ip) {
				var reason string
				switch {
				case subnet == nil:
					reason = "доверенная подсеть не задана"
				case ip == nil:
					reason = "заголовок отсутствует или не является IP-адресом"
				default:
					reason = "адрес вне доверенной подсети"
				}
				fail(reason)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
