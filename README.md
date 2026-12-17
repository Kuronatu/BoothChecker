<div align="center">

# BoothChecker

**BOOTH 구매·기프트 상품의 업데이트를 감지하고 파일 변경 내역을 Discord로 알리는 셀프 호스팅 봇**

[![Build and publish images](https://github.com/Kuronatu/BoothChecker/actions/workflows/build-images.yml/badge.svg)](https://github.com/Kuronatu/BoothChecker/actions/workflows/build-images.yml)
[![Go Version](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](go.mod)
[![Platforms](https://img.shields.io/badge/platforms-linux%2Famd64%20%7C%20linux%2Farm64-blue?logo=docker&logoColor=white)](Dockerfile)
[![Runtime](https://img.shields.io/badge/image-distroless%20~32MB-2496ED?logo=docker&logoColor=white)](Dockerfile)

<p>
  <a href="#주요-기능">주요 기능</a> ·
  <a href="#아키텍처">아키텍처</a> ·
  <a href="#빠른-시작">빠른 시작</a> ·
  <a href="#discord-명령어">명령어</a> ·
  <a href="#설정-레퍼런스">설정</a> ·
  <a href="#python-버전에서-마이그레이션">마이그레이션</a> ·
  <a href="#운영-및-문제-해결">운영 가이드</a> ·
  <a href="#개발-및-배포">개발</a>
</p>

</div>

---

**BoothChecker**는 [BOOTH.pm](https://booth.pm/)에서 구매하거나 선물로 받은 디지털 상품의 다운로드 목록을 주기적으로 감시합니다. 새 버전이 올라오면 압축 파일(`.zip`, `.unitypackage`) 내부까지 재귀적으로 비교해 HTML 변경 내역과 선택적 AI 요약을 Discord 채널로 전송합니다.

## 주요 기능

- **단일 Go 바이너리 & 초경량 컨테이너** — Discord 봇과 주기적 업데이트 체커를 하나의 정적 바이너리로 통합해 `distroless`(~32MB) 멀티아키텍처(`linux/amd64`, `linux/arm64`) 이미지로 실행합니다.
- **ZIP · UnityPackage 재귀 비교** — `.zip`과 중첩된 `.unitypackage` 내부까지 MD5 해시로 추적해 추가·삭제·변경·이름 변경을 컬러 HTML 트리로 생성합니다. ZIP 파일명은 `intent_encoding → utf-8 → cp932 → cp437` 순으로 안전하게 해석합니다.
- **FBX 전용 추적 모드** — VRChat·3D 에셋 업데이트에서 문서나 텍스처 변경은 건너뛰고 `.fbx` 파일의 해시 변화가 있을 때만 알림을 보낼 수 있습니다.
- **경량 주문·기프트 자동 조회** — 무거운 Selenium 대신 `chromedp/headless-shell`로 상품 페이지에서 구매 주문/기프트 번호를 자동 추출하며, 불필요한 GPU·미디어·트래커 리소스를 차단합니다.
- **선택적 Gemini 한국어 요약 & S3/R2 호스팅** — Google Gemini로 변경 목록을 간결한 한국어로 요약하고, HTML 변경 내역을 Cloudflare R2 등 S3 호환 스토리지에 업로드해 링크로 공유할 수 있습니다.
- **운영 장애 내성 설계** — 디스크 스트리밍 다운로드, `fsync` + 원자적 버전 파일 저장, 일시/영구 Discord 전송 오류 분리, 손상·암호화 아카이브 3회 실패 캡 및 기준선 복원을 내장합니다.

## 아키텍처

```mermaid
flowchart LR
    User(["Discord 사용자"]) <-->|슬래시 명령어 / 알림| App["app (Single Go Binary)<br/>Discord Bot + Checker Pool"]
    App <-->|계정·상품·채널| PG[("PostgreSQL 18")]
    App -->|주문·기프트 조회 CDP| Chrome["chrome<br/>chromedp/headless-shell"]
    Chrome --> BOOTH["BOOTH.pm"]
    App -->|크롤링 · 스트리밍 다운로드| BOOTH
    App -.->|선택: 변경 요약| Gemini["Google Gemini API"]
    App -.->|선택: HTML 호스팅| S3["S3 / Cloudflare R2"]
    App <-->|비교 기준 JSON · 임시 작업| Vol[("로컬 볼륨<br/>version/ · archive/ · changelog/")]
```

## 빠른 시작

### 사전 요구사항

- Docker & Docker Compose
- Discord 봇 토큰 ([Discord Developer Portal](https://discord.com/developers/applications))
  - **Bot → Message Content Intent** 활성화
  - 초대 범위: `bot`, `applications.commands`
  - 알림 채널 권한: 채널 보기, 메시지 보내기, 링크 임베드, 파일 첨부 (`@here` 멘션 포함)
- 추적할 상품에 접근할 수 있는 BOOTH 계정의 `_plaza_session_nktz7u` 쿠키 값

### 1. 저장소 클론 및 디렉토리 생성

```bash
git clone https://github.com/Kuronatu/BoothChecker.git
cd BoothChecker
mkdir -p version archive changelog
```

### 2. `config.json` 작성

저장소 루트에 `config.json`을 생성합니다. 전체 옵션 예시는 [config-sample.json](config-sample.json)을 참고하세요.

```json
{
  "refresh_interval": 600,
  "fbx_only": false,
  "chrome_cdp_url": "http://chrome:9222",
  "postgres": {
    "host": "postgres",
    "port": 5432,
    "dbname": "booth",
    "user": "booth_user",
    "password": "CHANGE_ME"
  },
  "discord_bot_token": "YOUR_DISCORD_BOT_TOKEN"
}
```

> [!IMPORTANT]
> `postgres.password`는 [docker-compose.yml](docker-compose.yml)의 `POSTGRES_PASSWORD`와 **반드시 동일**해야 합니다. 컨테이너끼리만 DB에 접속한다면 `docker-compose.yml`에서 `postgres`의 `ports: ["5433:5432"]`를 제거하는 것을 권장합니다.

### 3. 컨테이너 실행

```bash
docker compose up -d --build
docker compose logs -f app
```

로그에 `Logged in as`, `Synced 6 command(s)`, `BoothChecker cycle started`가 출력되면 정상 기동된 것입니다.

> [!TIP]
> 로컬 빌드 대신 GHCR 사전 빌드 이미지를 사용하려면 [docker-compose.yml](docker-compose.yml)의 `app` 서비스에서 `build:` 블록을 `image: ghcr.io/kuronatu/booth-checker:latest`로 바꾼 뒤 `docker compose pull && docker compose up -d`를 실행하세요.

### 4. 계정 및 상품 등록

BOOTH에 로그인한 브라우저의 개발자 도구에서 `_plaza_session_nktz7u` 쿠키의 **값만** 복사한 뒤, 알림을 받을 Discord 채널에서 아래 순서로 명령어를 실행합니다.

```text
/booth cookie:<BOOTH 세션 쿠키 값>
/item_add item_number:<상품 번호>
/item_list
```

> [!CAUTION]
> BOOTH 세션 쿠키는 계정 접근 권한을 가진 비밀값입니다. 슬래시 명령어 응답은 본인에게만 보이지만 쿠키는 PostgreSQL에 평문으로 저장됩니다. 신뢰하는 서버에서 운영하고 `config.json`과 DB 백업을 외부에 노출하지 마세요.

## Discord 명령어

| 명령어 | 설명 |
| --- | --- |
| `/booth cookie:<값>` | BOOTH 세션 쿠키를 등록하거나 만료된 쿠키를 갱신합니다. |
| `/booth_del` | 계정 등록을 해제합니다. 등록된 상품을 `/item_del`로 모두 삭제한 뒤 실행해야 합니다. |
| `/item_add item_number:<번호> [...]` | 상품과 현재 알림 채널을 등록합니다. 구매·기프트 주문 번호를 자동으로 조회합니다. |
| `/item_list` | **현재 채널**에 연결된 본인의 등록 상품 목록을 확인합니다. |
| `/item_del item:<번호>` | 본인의 상품과 연결된 알림 채널 정보를 삭제합니다. |
| `/noti_update item_number:<번호>` | 해당 상품의 알림 채널을 명령어를 실행한 현재 채널로 변경합니다. |

<details>
<summary><strong><code>/item_add</code> 선택 옵션 상세 보기</strong></summary>

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `item_name` | BOOTH 상품명 | 알림 임베드에 표시할 커스텀 이름 |
| `order_number` | 자동 조회 | 자동 조회가 어려운 경우 수동 지정하는 일반 구매 주문 번호 (기프트 주문에는 사용 금지) |
| `intent_encoding` | `shift_jis` | ZIP 파일명 해석에 우선 사용할 인코딩 |
| `summary_this` | `true` | 해당 상품의 Gemini 요약 활성화 여부 (전역 Gemini 설정 필요) |
| `fbx_only` | `config.json`의 `fbx_only` | 해당 상품에서 `.fbx` 변경점만 추적·알림할지 여부 |

> 상품별 옵션을 수정하는 별도 명령어는 없으므로, 옵션을 바꾸려면 `/item_del` 후 다시 `/item_add`로 등록하세요. 기존 `version/json` 기록은 유지됩니다.

</details>

## 업데이트 감지 및 장애 처리

1. 등록된 주문·기프트 페이지에서 다운로드 ID 목록을 수집합니다.
2. 이전 비교 기준(`version/json/<order_num>.json`)과 정렬된 다운로드 ID 목록을 비교합니다. 순서만 바뀐 경우는 무시합니다.
3. 변경이 감지되면 파일을 디스크로 스트리밍 다운로드하고 ZIP·UnityPackage 내부를 재귀 분석해 MD5 해시 diff와 HTML 변경 내역을 생성합니다.
4. Discord로 알림(및 HTML 첨부 또는 S3 링크)을 전송하고 버전 기준 파일을 원자적으로 갱신합니다.

> [!NOTE]
> 상품 설명 텍스트 수정이나 다운로드 ID가 바뀌지 않는 파일 교체는 감지하지 않습니다. 파일 비교는 다운로드 ID 목록이 변경되었을 때만 수행됩니다.

| 실패 상황 | 동작 방식 |
| --- | --- |
| **일시적 Discord 전송 실패** (네트워크, 5xx, 429) | 버전 기준을 갱신하지 않고 다음 사이클에 알림을 재전송합니다. |
| **영구적 Discord 전송 실패** (채널 삭제, 권한 부족 등 4xx) | 무한 재시도를 막기 위해 알림 없이 버전 기준을 갱신합니다. |
| **파일 분석 실패** (암호화 ZIP, 손상 아카이브 등) | 동일 다운로드 목록 기준 **3회 연속 실패** 시 경고 문구와 함께 변경 내역 없이 알리고, 마지막 정상 파일 트리를 보존한 채 버전을 갱신합니다. |
| **HTML 첨부 실패** | 본문 알림이 이미 전달되었다면 중복 멘션을 막기 위해 버전을 갱신하고 첨부만 건너뜁니다. |

## 설정 레퍼런스

설정은 루트의 `config.json`에서 읽으며(`-config` 플래그로 경로 지정 가능), 수정 후 `docker compose restart app`으로 반영합니다.

### 기본 설정

| 키 | 필수 | 기본값 | 설명 |
| --- | :---: | --- | --- |
| `refresh_interval` | O | — | 검사 사이클 완료 후 다음 검사까지 대기할 시간(초, 양의 정수) |
| `postgres` | O | — | `host`, `port`(기본 `5432`), `dbname`, `user`, `password`, `sslmode`(선택) |
| `discord_bot_token` | O* | — | Discord 봇 토큰 (`dry_run: true`일 때 생략 가능) |
| `fbx_only` | | `false` | `/item_add` 시 적용할 FBX 전용 모드 기본값 |
| `max_workers` | | `2` | 동시에 검사할 상품 워커 고루틴 수 |
| `archive_retention_days` | | `30` | `archive/` 보관 폴더 자동 삭제 기간(일). `0` 이하는 비활성화 |
| `chrome_cdp_url` | | `http://chrome:9222` | 주문 자동 조회용 Chrome DevTools Protocol 주소 (`http://`, `ws://` 지원) |
| `dry_run` | | `false` | `true` 시 Discord 기동·알림, Gemini, S3, 버전 갱신 생략 |

<details>
<summary><strong>선택 설정: Gemini 요약 / S3 호환 스토리지 / Syslog / Dry run</strong></summary>

#### Gemini 요약

```json
{
  "gemini_api_key": "YOUR_GEMINI_API_KEY",
  "gemini_model": "gemini-3.5-flash-lite"
}
```

- API 키와 유효한 문자열 모델명을 **둘 다** 지정해야 활성화됩니다(기본 모델 없음).
- 파일 본문은 전송하지 않으며, 파일명·경로·변경 상태 목록만 전달합니다. API 오류나 빈 응답 시 요약 없이 알림을 계속 전송합니다.

#### S3 호환 스토리지 (Cloudflare R2 등)

```json
{
  "s3": {
    "endpoint_url": "https://YOUR_S3_ENDPOINT",
    "bucket_name": "YOUR_BUCKET_NAME",
    "bucket_access_url": "changelog.example.com",
    "access_key_id": "YOUR_ACCESS_KEY_ID",
    "secret_access_key": "YOUR_SECRET_ACCESS_KEY"
  }
}
```

- HTML은 `changelog/<UUID>.html` 경로에 업로드되며 Discord 알림에 링크가 삽입됩니다.
- `bucket_access_url`은 `https://`와 끝의 `/` 없이 입력합니다.
- **S3가 설정된 상태에서 업로드가 실패해도 Discord 직접 첨부로 자동 전환하지 않습니다.**

#### Syslog 외부 전송

```json
{
  "logging": {
    "syslog": {
      "enabled": true,
      "address": "syslog.example.com",
      "port": 514
    }
  }
}
```

- 콘솔 출력과 함께 지정된 UDP 주소로 로그를 전송합니다(기본 포트 `514`).

#### Dry run 주의사항

- `"dry_run": true`는 Discord·Gemini·S3·버전 파일 갱신을 건너뛰지만, BOOTH 요청·다운로드·압축 해제·로컬 HTML 생성·아카이브 정리는 수행합니다. 운영 데이터와 분리된 환경에서 사용하세요.

</details>

## Python 버전에서 마이그레이션

기존 Python 2-컨테이너 구성에서 데이터를 유지한 채 바로 전환할 수 있습니다.

| 항목 | 기존 (Python) | 현재 (Go) | 호환성 |
| --- | --- | --- | --- |
| 앱 컨테이너 | `booth-checker` + `booth-discord` | `app` (단일 바이너리) | 내부 HTTP API 제거 |
| 브라우저 컨테이너 | `selenium/standalone-chrome` | `chromedp/headless-shell` | 메모리 대폭 절감 |
| PostgreSQL DB | `postgres:18.1` (`postgres-data`) | 동일 | **100% 스키마 호환** |
| 비교 기준 파일 | `./version/json/*.json` | 동일 | **100% 포맷 호환** |
| `config.json` | `discord_api_url`, `selenium_url` | `chrome_cdp_url` (생략 시 기본값) | 구 키 자동 무시 |

```bash
# 기존 고아 컨테이너(booth-discord 등)를 정리하며 단일 Go 구성으로 전환
docker compose up -d --build --remove-orphans
```

## 운영 및 문제 해결

### 서비스 및 데이터 보관

| 서비스 / 경로 | 역할 |
| --- | --- |
| `app` | Discord 슬래시 명령어, 주기적 업데이트 검사, 아카이브 diff, 알림 전송 |
| `postgres` | BOOTH 쿠키, 상품 설정, 알림 채널 저장 (`postgres-data` 볼륨) |
| `chrome` | `chromedp/headless-shell` 주문·기프트 조회 (GPU·WebGL·Vulkan·오디오 비활성화) |
| `./version/` | 주문별 비교 기준 JSON (**PostgreSQL과 함께 백업 필수**) |
| `./archive/` | `archive_this` 활성화 상품의 다운로드 보관 (`archive_retention_days`에 따라 정리) |
| `./changelog/` | Discord 전송/S3 업로드용 임시 HTML (전송 후 자동 삭제) |

```bash
# 재빌드 및 업데이트 적용
docker compose up -d --build

# 최근 로그 확인
docker compose logs --tail=100 app

# 종료 (DB 볼륨 유지 — down -v는 DB를 삭제하므로 주의)
docker compose down
```

<details>
<summary><strong>자주 겪는 문제 해결 (Troubleshooting)</strong></summary>

- **봇 로그인·명령어 동기화 실패:** `discord_bot_token`, Message Content Intent, 서버 초대 범위를 확인하고 `docker compose logs app`을 점검하세요.
- **상품 등록(`/item_add`)·검사 실패:** BOOTH 세션 쿠키가 만료되었을 가능성이 높습니다. 다시 로그인해 `/booth`로 쿠키를 갱신하고, 구매/기프트 여부와 `chrome` 컨테이너 상태를 확인하세요.
- **알림이 오지 않음:** 해당 채널에서 `/item_list`로 등록 여부를 확인하고 필요 시 `/noti_update`를 실행하세요. 채널 권한, 다운로드 ID 변경 여부, `fbx_only` 설정도 함께 확인하세요.
- **요약이 표시되지 않음:** `gemini_api_key`, `gemini_model`, 상품의 `summary_this`, `dry_run` 설정을 확인하세요. API 호출 실패나 빈 응답 시 요약은 생략됩니다.
- **변경 내역 링크·첨부가 없음:** `app` 로그에서 아카이브 파싱 오류(암호화 ZIP 등) 또는 S3 업로드 오류를 확인하세요.

</details>

## 개발 및 배포

### 로컬 테스트

Go 1.26 환경에서 정적 검사와 레이스 검출 테스트를 실행합니다.

```bash
go vet ./...
go test -race -v ./...
```

로컬에 Go가 설치되어 있지 않다면 Docker로 동일하게 실행할 수 있습니다.

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.26-alpine sh -c "go vet ./... && go test -v ./..."
```

### 프로젝트 구조

```text
.
├── cmd/boothchecker/          # 단일 바이너리 엔트리포인트 및 graceful shutdown
├── internal/
│   ├── archive/               # ZIP 인코딩 폴백 해제, UnityPackage 추출, 스트리밍 MD5
│   ├── booth/                 # BOOTH HTML 크롤링, 스트리밍 다운로드, chromedp 주문 조회
│   ├── checker/               # 워커 풀 파이프라인, 실패 재시도 캡, 아카이브 정리
│   ├── config/                # config.json 로더 및 엄격 검증
│   ├── db/                    # PostgreSQL(pgxpool) 스키마 및 CRUD
│   ├── diff/                  # 일반/FBX 변경점 비교, 내장 HTML 템플릿, 원자적 JSON 저장
│   ├── discord/               # Discord 슬래시 명령어 6종 및 임베드 알림·오류 분류
│   ├── logging/               # 콘솔 및 UDP Syslog 로거
│   ├── storage/               # S3/Cloudflare R2 HTML 업로더
│   └── summary/               # Google Gemini 변경 내역 한국어 요약
├── Dockerfile                 # 멀티스테이지 정적 크로스 컴파일 (distroless)
├── docker-compose.yml         # app + postgres + chromedp/headless-shell 구성
└── .github/workflows/         # Go 테스트 및 멀티아치 GHCR 빌드·게시 워크플로
```

### 이미지 빌드 및 태그 정책

GitHub Actions([build-images.yml](.github/workflows/build-images.yml))는 `go vet` 및 `go test -race` 통과 후 `linux/amd64`, `linux/arm64` 멀티아키텍처 이미지(`ghcr.io/kuronatu/booth-checker`)와 빌드 출처 증명(attestation)을 게시합니다.

| 트리거 | 게시 태그 | 비고 |
| --- | --- | --- |
| 릴리스 태그 (`v*`, 예: `v2.0.0`) | `2.0.0`, `2.0`, `2`, `latest`, `sha-<7자리>` | 정식 SemVer 릴리스만 `latest` 갱신 |
| `main` 브랜치 푸시 | `main`, `latest`, `sha-<7자리>` | 최신 개발 안정판 |
| `main` 대상 PR | `pr-<PR 번호>` | `latest` 미갱신 (외부 포크·Dependabot은 빌드만 수행) |
| 주간 예약 (월요일 09:00 KST) | `main`, `latest`, `sha-<7자리>` | 캐시 없이 베이스 이미지 최신화 |

---

<sub>변경 내역 HTML은 Google Fonts의 <a href="https://www.jetbrains.com/lp/mono/">JetBrains Mono</a> 및 <a href="https://fonts.google.com/noto">Noto Sans JP·KR</a>을 사용합니다.</sub>
