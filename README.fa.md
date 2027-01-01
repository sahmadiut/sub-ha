[English](README.md) | فارسی

# sub-ha — پروکسی معکوس پایدار (High-Availability) برای سابسکریپشن، ربات و API

`sub-ha` یک پروکسی معکوس سبک و تک‌فایلی (نوشته‌شده با Go) در لایه ۷ است که برای سرورهای واسط ایران جهت انتقال پایدار ترافیک به سرور خارج (لینک‌های سابسکریپشن V2Ray، وب‌هوک ربات‌ها و درخواست‌های API/اسکریپت بین سرورهای ایران و سرور خارج) با فیل‌اوور چندلایه خودکار طراحی شده است.

## ویژگی‌های کلیدی

- **لایه ۱ (Tier 1) — تانل‌های مستقیم مستقل از ابزار:** هر تانل پورت‌فوروارد مستقیم (`gotunnel`، `backhaul`، `wstunnel`، `rathole`، `frp` و...) را به‌عنوان اولویت ۱ با کمترین تأخیر نگه می‌دارد؛ با پین کردن SNI دامنه خارج و پشتیبانی اختیاری از چک سریع سوکت `gotunnel` در کمتر از ۱ میلی‌ثانیه.
- **لایه ۲ (Tier 2) — دامنه‌های پشتیبان مستقیم HTTPS/CDN (بدون Xray):** پیش از استفاده از Xray، به‌صورت خودکار روی دامنه‌های پشتیبان پشت CDN (مانند ابرآروان و کلودفلر) سوییچ می‌کند. SNI و هدر `Host` خروجی را روی دامنه همان CDN تنظیم کرده، دامنه اصلی را در `X-Forwarded-Host` ارسال می‌کند، مسیر/کوئری/متد/بدنه و هدرهای احراز هویت را حفظ می‌کند و CDNهای سالم را بر اساس TTFB واقعی (EWMA) رتبه‌بندی می‌کند.
- **لایه ۳ (Tier 3) — استخر پروکسی Xray بدون قطعی:** لینک‌های `vless://`، `vmess://`، `trojan://` و `ss://` را از فایل `/etc/sub-ha/configs.txt` در قالب یک پردازش واحد `xray` مدیریت می‌کند. با هر ویرایش در `configs.txt`، جابه‌جایی بدون قطعی (Blue/Green روی پورت‌های `20001+` و `21001+`) به‌صورت خودکار انجام می‌شود.
- **تلاش مجدد خودکار در همان درخواست و حفظ استریم/دانلود:** با تایم‌اوت‌های کوتاه (`dial_timeout: 2s` و `response_header_timeout: 3s`) در صورت قطعی تانل بلافاصله به مسیر سالم بعدی سوییچ می‌کند، اما پس از دریافت هدر پاسخ، ارتباط را قطع نمی‌کند تا درخواست‌های طولانی اسکریپت‌ها و دانلود فایل‌ها دچار قطعی نشوند.
- **تلاش مجدد ایمن برای `POST` و حفظ کامل هدرها:** تمام هدرهای احراز هویت و سفارشی (`Authorization`، `Cookie`، هدرهای `X-*`) و هدرهای سابسکریپشن (`subscription-userinfo`، `profile-title`) را دقیقاً حفظ می‌کند. به‌صورت پیش‌فرض (`allow_post_body_retry: false`) درخواست‌های `POST` فقط در خطاهای پیش از ارسال بدنه تکرار می‌شوند تا وب‌هوک ربات‌ها دوباره اجرا نشوند.
- **لایه ۴ (Tier 4) — کش اضطراری فقط برای سابسکریپشن‌ها:** کش درون‌حافظه‌ای (بدون ذخیره روی دیسک) با تفکیک `User-Agent` کلاینت‌ها (V2RayNG، Clash، Sing-box) که **صرفاً** برای پاسخ‌های سابسکریپشن (بر اساس `path_prefixes` یا هدرهای سابسکریپشن) فعال است و مسیرهای عمومی API و اسکریپت‌ها هرگز کش نمی‌شوند.

## معماری سیستم

```text
کلاینت (اپ V2Ray / وب‌هوک ربات / اسکریپت‌های سرورهای ایران)
        │ HTTPS :443
        ▼
[ لایه TLS لبه: Nginx (پیشنهادی) یا TLS داخلی Go ]
        │ HTTP 127.0.0.1:9000
        ▼
[ sub-ha ]
   ├── لایه ۱: تانل‌های مستقیم اصلی (127.0.0.1:10443 و...)
   │     └── چک سریع اختیاری سوکت gotunnel (/run/gotunnel/edge.sock)
   ├── لایه ۲: دامنه‌های پشتیبان مستقیم HTTPS/CDN (ابرآروان، کلودفلر و...)
   │     └── تنظیم خودکار SNI و Host برای هر CDN + ارسال X-Forwarded-Host + رتبه‌بندی EWMA
   ├── لایه ۳: استخر Xray تک‌پردازشی (پورت‌های SOCKS5 به‌صورت Blue/Green)
   │     └── رتبه‌بندی بر اساس TTFB واقعی (EWMA) + کول‌داون تصاعدی
   └── لایه ۴: کش اضطراری در حافظه (فقط برای GET سابسکریپشن در قطعی ۱۰۰٪)
```

## نصب سریع — حالت آنلاین

نصب تک‌خطی:

```bash
curl -fsSL https://raw.githubusercontent.com/sahmadiut/sub-ha/main/install.sh | sudo bash
```

در صورت محدودیت دسترسی به گیت‌هاب روی سرور ایران، از پروکسی لوکال یا میرور استفاده کنید:

```bash
curl -fsSL --proxy socks5://127.0.0.1:10808 https://raw.githubusercontent.com/sahmadiut/sub-ha/main/install.sh | sudo bash -s -- --proxy socks5://127.0.0.1:10808

# یا با استفاده از میرور گیت‌هاب:
curl -fsSL https://ghproxy.example.com/https://raw.githubusercontent.com/sahmadiut/sub-ha/main/install.sh | sudo bash -s -- --mirror https://ghproxy.example.com/
```

## نصب کاملاً آفلاین (بدون نیاز به اینترنت روی سرور ایران)

۱. بسته آفلاین `sub-ha-offline-linux-amd64.tar.gz` (یا `arm64`) را از بخش GitHub Releases روی سیستم شخصی خود دانلود کنید.
۲. فایل را با `scp` به سرور ایران منتقل کنید:
```bash
scp sub-ha-offline-linux-amd64.tar.gz root@IRAN_SERVER_IP:/root/
```
۳. نصب را بدون هیچ درخواست شبکه خارجی اجرا کنید:
```bash
sudo bash install.sh --offline /root/sub-ha-offline-linux-amd64.tar.gz
# یا پس از اکسترکت کردن:
tar -xzf sub-ha-offline-linux-amd64.tar.gz && cd sub-ha-offline && sudo bash install.sh --offline
```

## پیکربندی

### ۱. ویرایش `/etc/sub-ha/config.yaml`

دامنه سرور خارج را در `upstream.host`، تانل‌های مستقیم را در `primary_tunnels` (لایه ۱) و دامنه‌های پشتیبان CDN را در `fallback_upstreams` (لایه ۲) تنظیم کنید:

```yaml
upstream:
  scheme: "https"
  host: "sub.example.com"
  port: 443
  health_path: "/healthz"
  expected_status_codes: [200, 204, 301, 302, 401, 403, 404]

primary_tunnels:
  - name: "gotunnel-main"
    addr: "127.0.0.1:10443"
    driver: "gotunnel"            # برای backhaul، wstunnel، rathole و frp مقدار "generic" بگذارید
    admin_socket: "/run/gotunnel/edge.sock"
    priority: 1

fallback_upstreams:
  - name: "arvan-cdn"
    url: "https://arvan.example.com"
    forward_original_host: true   # تنظیم SNI و Host روی arvan.example.com و ارسال دامنه اصلی در X-Forwarded-Host
  - name: "cloudflare-cdn"
    url: "https://cloud.example2.com"
    forward_original_host: true
```

### ۲. افزودن کانفیگ‌های پشتیبان در `/etc/sub-ha/configs.txt` (لایه ۳)

در هر خط یک لینک V2Ray (`vless://`، `vmess://`، `trojan://` یا `ss://`) قرار دهید. خطوط خالی و خطوطی که با `#` شروع می‌شوند نادیده گرفته می‌شوند. با ذخیره فایل، استخر Xray به‌صورت خودکار و بدون قطعی ریلود می‌شود.

### ۳. اعتبارسنجی و اجرا

```bash
sub-ha validate -config /etc/sub-ha/config.yaml
sudo systemctl enable --now sub-ha
```

## تعویض یا افزودن تانل‌های اصلی

پورت‌فوروارد خود را از `0.0.0.0:443` به یک پورت لوکال منتقل کنید (مثلاً `127.0.0.1:10443 -> foreign:443`):

- **`gotunnel`:** مقدار `driver: "gotunnel"` و مسیر `admin_socket: "/run/gotunnel/edge.sock"` را تنظیم کنید. در صورت عدم دسترسی به سوکت، `sub-ha` خودکار به تست HTTP استاندارد برمی‌گردد.
- **`backhaul` / `wstunnel` / `rathole` / `frp`:** مقدار `driver: "generic"` و آدرس لوکال (مثل `127.0.0.1:10443`) را تنظیم کنید.
- **چند تانل همزمان:** می‌توانید چند تانل با `priority: 1`، `priority: 2` و... در `primary_tunnels` تعریف کنید.

## راه‌اندازی TLS روی پورت ۴۴۳

### روش اول: پشت Nginx + Certbot (پیشنهادی)

فایل نمونه `/etc/sub-ha/nginx.example.conf` را به `/etc/nginx/sites-available/sub-ha.conf` کپی کنید، دامنه خود را جایگزین کرده و گواهی SSL را با Certbot بگیرید. گزینه `proxy_buffering off;` را حفظ کنید تا استریم API و دانلود فایل‌ها بدون تأخیر عبور کند.

### روش دوم: حالت مستقل بدون Nginx

در `/etc/sub-ha/config.yaml` مقادیر `listen.addr: "0.0.0.0:443"` و `listen.tls.enabled: true` را فعال کرده و مسیر `cert_file` و `key_file` را وارد کنید.

## مانیتورینگ، ارتقا و عیب‌یابی

- **مشاهده وضعیت زنده تمام لایه‌ها (تانل‌ها، CDNها، استخر Xray و کش):**
  ```bash
  sub-ha status
  # خروجی خام JSON:
  sub-ha status -json
  ```
- **ریلود دستی استخر Xray:**
  ```bash
  curl -X POST http://127.0.0.1:9090/reload
  ```
- **مشاهده لاگ سرویس:**
  ```bash
  journalctl -u sub-ha -f
  ```
- **ارتقای امن:** کافیست `install.sh` را دوباره اجرا کنید (آنلاین یا `--offline`). فایل‌های `/etc/sub-ha/config.yaml` و `/etc/sub-ha/configs.txt` هرگز بازنویسی نمی‌شوند.
- **حذف سرویس:**
  ```bash
  sudo bash install.sh --uninstall          # حفظ تنظیمات در /etc/sub-ha
  sudo bash install.sh --uninstall --purge  # حذف کامل سرویس و تنظیمات
  ```
