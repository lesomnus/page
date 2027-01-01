# MVP 동작과 운영

## 구성

```mermaid
flowchart LR
    GitHub[GitHub 저장소] --> Sync[Git sync: 발견·게시·보존·GC]
    Sync --> Store[S3: 파일·출처·공개 참조]
    Store --> Serve[HTTP 데이터 평면]
    Serve --> Browser[운영·preview URL]
    Store --> API[payday 생성 읽기 전용 API]
```

데이터 평면은 게시된 Storage 상태만 읽는다. GitHub와 sync는 HTTP 요청 처리
경로에 없다. 각 sync는 stable source ID로 자기 배포를 관리하고 Storage에 남은
소유권·출처로 재시작 후 상태를 복원한다. 한 앱의 수명주기 소유자는 하나다.
리소스·서비스 계약은 payday로 생성하며 실제 Get/List는 Storage 구현이다.
SQL Sink·DB·분산 락·다중 객체 트랜잭션을 요구하지 않는다.

## 설정

전체 예시는 `page.yaml`이다.

```yaml
listen: ":8080"
api_listen: "127.0.0.1:50051"
base_domain: example.com
preview_style: flat
preview_alias_mode: qualified
refresh_interval: 5m
storage:
  bucket: page
  prefix: page
  region: us-east-1
  endpoint: http://127.0.0.1:19090
  path_style: true
github:
  - id: github-acme
    owner: acme
    owner_type: org
    token: ""
    repository_pattern: '^([a-z0-9][a-z0-9-]*)\.app$'
    branch: main
    manifest_path: page.yaml
    poll_interval: 1m
    gc_grace: 24h
    asset_retention: 24h
    branches: ["main", "develop", "feature/*"]
    tags: ["v*"]
    tag_retention: # 없으면 맞는 tag를 모두 게시한다
      semver:
        minors: 3
        patches: 1
        line_aliases: false
    recent_commits: 10
```

- `id`는 프로세스가 바뀌어도 유지하는 소스 설정 ID다. 다른 owner가 기존 사이트
  이름을 점유하려 하면 거부한다.
- `owner_type`은 `org` 또는 `user`다. 이름 정규식의 첫 캡처를 소문자 사이트 이름으로
  사용한다. DNS label 검증과 같은 탐색 내 이름 충돌 검증을 수행한다.
- `branch`가 비어 있으면 저장소의 기본 브랜치가 운영 대상이다.
- `token`이 비어 있으면 `GITHUB_TOKEN`을 읽는다. `token: "${SOURCE_TOKEN}"`처럼
  별도 환경 변수도 사용할 수 있다. `config` 명령은 토큰을 가린다.
- `branches`와 `tags`는 짧은 Git ref 이름에 적용하는 glob이다. `*`는 전체를 선택한다.
- `tag_retention.semver`는 `tags`에 맞은 tag 중 게시 상태로 둘 버전을 고른다. `minors`는
  최신 `major.minor` 라인 수(major를 가리지 않고 센다), `patches`는 라인마다 둘 최신 버전
  수이며 0은 제한 없음이다. 아래 [tag 보존](#tag-보존)에 규칙을 적었다.
- `recent_commits`는 운영 브랜치의 first-parent를 따라 선택할 커밋 수다. 기본은 10이고,
  커밋 시간순이나 최근 성공 배포 수를 의미하지 않는다.
- `asset_retention`은 운영 전환 뒤 이전 릴리스의 불변 자산을 제공할 기간이며 기본은
  24시간이다. `gc_grace`는 공개 참조와 자산 유예가 모두 끝난 릴리스의 삭제 대기 기간이다.
- 업로드 제한은 `max_archive_bytes`(압축/확장 아카이브, 기본 256 MiB),
  `max_file_bytes`(기본 64 MiB), `max_files`(기본 10,000)로 설정한다.

### tag 보존

`tag_retention.semver`가 있으면 sync는 패스마다 저장소의 tag 목록만으로 게시할 tag를 다시
계산한다.

- `1.2.3`이나 `v1.2.3`처럼 `MAJOR.MINOR.PATCH`를 모두 갖춘 tag만 버전으로 센다. `nightly`,
  `v2`, `v2.0`처럼 그렇지 않은 tag는 순서를 매길 수 없으므로 정책과 무관하게 게시한다.
- prerelease(`v2.1.0-rc.1`)는 그 라인에 정식 버전이 없는 동안만 그 라인의 버전으로 센다.
  정식 버전이 생기면 그 라인의 prerelease는 모두 내린다. prerelease만 있는 라인도 `minors`의
  한 자리를 차지한다.
- 고르지 않은 tag는 아카이브를 받지 않고 게시하지 않는다. 게시되어 있던 tag는 다음 패스에서
  preview 이름을 잃고, 다른 branch·tag·최근 커밋이 가리키지 않는 릴리스는 `gc_grace` 뒤에
  삭제한다. 그 뒤에는 그 릴리스로 pin·rollback할 수 없다. 운영 릴리스와 pin 대상은 정책과
  무관하게 남는다.
- 창 밖 라인에 뒤늦게 찍은 버전(`v2.0.0` 뒤의 `v1.0.2`)은 게시하지 않는다. 최신 tag를
  지우면 창이 뒤로 밀려 이전 tag를 다시 게시한다. 정책을 없애거나 수를 늘리면 GitHub에 남은
  tag를 다시 게시한다.
- `line_aliases: true`면 남긴 라인마다 `v2.0` 같은 `major.minor` 이름을 그 라인의 최신 정식
  버전에 tag로 함께 게시한다. 새 patch를 찍으면 이름이 그 버전으로 옮겨 간다. 이름은 최신
  버전 tag의 `v` 유무를 따르고, prerelease만 있는 라인에는 만들지 않는다. 저장소에 같은
  이름의 실제 tag가 있으면 만들지 않는다. `status`에는 `refs/tags/v2.0`인 tag로
  보이며, `preview_alias_mode: tag-first`에서 `v2-0--foo.example.com`으로 제공한다.

AWS 자격 증명은 SDK의 표준 환경 변수·프로파일·실행 환경 자격 증명 체인을 따른다.
실제 AWS S3에서는 버킷을 먼저 만들고 endpoint를 비운다. sync에는 해당 prefix의
객체 읽기·쓰기·삭제와 버킷 목록 권한이 필요하며 서빙 프로세스는 읽기·목록 권한으로
실행할 수 있다. 배포 제어 CLI에는 읽기·목록과 제어 객체 쓰기 권한이 필요하다.
자격 증명은 게시 메타데이터에 넣지 않는다.

## 발견·게시 계약

```text
acme/foo.app/
  page.yaml
  public/
    index.html
    assets/app.js
```

```yaml
schemaVersion: 1
publish:
  directory: public
```

대상 저장소의 배포 파일은 기본적으로 `page.yaml`이며, 호스팅 프로세스의 `--config` 파일과는 별개다.
스키마 버전은 1이고 게시 디렉터리는 레포 내 상대 경로이며 `.`도 허용한다. 배포 파일과 게시 파일은
같은 전체 SHA에서 읽는다. 알 수 없는 필드·중복 키·여러 YAML 문서·64 KiB 초과 파일은 거부한다.
`access`와 `hosts`는 운영 ref의 head에서만 해석·검증하고 다른 커밋에서는 받아들이기만 한다
([누가 볼 수 있는가](#누가-볼-수-있는가), [다른 도메인의 이름](#다른-도메인의-이름)).

기본 배포 설정은 `page.yaml`만 읽는다. 없으면 해당 커밋은 배포 대상에서 제외한다.
`manifest_path`로 다른 경로를 명시한 경우에는 그 파일만 읽으며 자동 fallback은 없다.
빌드를 실행하지 않으며 게시 디렉터리의 symlink·특수 파일·경로 탈출을 거부한다.

시작·정기 polling 때는 전체 저장소 목록을 탐색한다. 설정한 webhook은 알림에 지정된
저장소만 다시 동기화한다. 필요한 저장소·ref 목록과
그래프 조회가 성공한 결과를 기준으로 사이트를 갱신한다. 선택한 커밋을 임시 디스크에
내려받아 검증하고 파일 업로드 뒤 manifest를 작성한다. 마지막에 작은 사이트 공개
참조 객체를 교체한다. 미완성 업로드는 공개되지 않으며 실패 시 이전 성공 배포를 유지한다.

설정한 S3 prefix 아래의 구조:

```text
sites/foo/site.json
sites/foo/control.json
sources/github-acme/sites/foo/blobs/<sha256-of-body>
sources/github-acme/sites/foo/releases/<release-id>/
  upload.json
  release.json
  serving-v2.json
  index/<첫 바이트 hex>.json
```

`owner`는 수명주기 소유자이며 `origin`은 소스 종류·레포 ID·커밋·게시 디렉터리다.
`site.json`의 `declared`에는 운영 ref head의 `access`·`hosts`와 그 커밋을, `hosts`의 이름마다
sync가 그 선언을 처음 본 시각(`since`)을 기록한다.
Storage의 `release.json`은 서버가 작성하는 완료 manifest이며 앱의 `page.yaml`과 별개다.
내부 release ID와 Git SHA는 다른 식별자다. 파일 metadata에는 MIME·크기·SHA-256을,
사이트 객체에는 운영·preview 참조와 GC 대기 상태를 기록한다.

파일 본문은 사이트별 `blobs/` 아래에 내용의 SHA-256으로 한 번만 저장한다. 같은 사이트의
릴리스가 바뀌지 않은 파일을 공유하므로, 커밋마다 바뀐 본문만 올린다. 게시는 먼저 해시를
계산하고 같은 크기의 blob이 있으면 올리지 않는다. 올리는 동안 본문이 바뀌면 그 blob을 지우고
게시를 실패시킨다. 릴리스를 지운 GC 패스는 사이트의 남은 릴리스(완료·대기)가 참조하지 않는
blob을 지운다. 한 소스가 같은 사이트의 게시와 GC를 순서대로 하며, 그래도 다른 writer에
대비해 최근 1시간 안에 쓴 blob은 남긴다. 프로세스가 시작한 뒤 사이트마다 한 번은 릴리스
삭제가 없어도 blob을 정리한다.

`serving-v2.json`에는 파일 목록 없이 릴리스 식별 정보와 라우팅 설정만 기록한다. 각 파일의
크기·MIME·SHA-256·immutable 여부는 경로 SHA-256의 첫 바이트로 나눈 `index/` 샤드(최대
256개)에 기록한다. 샤드마다 소유자·사이트·릴리스 ID·레포 ID·생성 시각을 확인하며, 경로가
다른 샤드에 들어 있으면 거부한다. 파일이 몇 개든 릴리스 하나는 샤드 256개 이하로 기록된다.
본문과 이 메타데이터를 업로드한 뒤 완료 manifest를 기록한다. 캐시가 없는 최초 조회는
완료 manifest의 존재와 현재 descriptor 형식을 확인한다. 이전 Storage 형식(`manifest.json`·
`serving.json`·`metadata/`·`files/`)은 읽지 않는다.

## pages.json 라우팅

게시 디렉터리 루트의 `pages.json`은 선택적 라우팅 설정이며 저장소의 `page.yaml` 배포 파일과 별개다.
설정과 대상 파일 목록을 게시 전에 검증하며 완성된 릴리스에 고정한다.
알 수 없는 필드·지원하지 않는 버전·잘못된 대상·64 KiB를 넘는 설정은 게시를 거부한다.
실패한 배포가 기존 운영 배포를 바꾸지 않는다.

```text
public/
  pages.json
  index.html
  about.html
  404.html
  guides/start.html
  assets/app.a1b2.js
```

[examples/pages.json](../examples/pages.json)은 위 파일 목록에 적용할 수 있는 예시다.
핵심 필드는 다음과 같다.

| 필드 | 동작 |
| --- | --- |
| `schemaVersion` | 현재 `1` |
| `routing.cleanUrls` | `/about`을 `about.html`로 조회. 기본 `false` |
| `routing.index` | 디렉터리 index 파일명. 기본 `index.html` |
| `routing.trailingSlash` | `preserve`(기본), `append`, `remove`. 파일 자체의 URL은 우선하며 index·clean URL에 적용 |
| `routing.routes` | 선언 순서대로 첫 일치 규칙의 `rewrite` 또는 `redirect` 수행 |
| `routing.fallback` | 파일이 없는 HTML 탐색에 `rewrite` 적용. `exclude` 경로는 제외 |
| `routing.errorPages.404` | 파일이 없는 요청에 지정 문서를 HTTP 404로 응답 |
| `headers` | 원래 요청 경로에 일치하는 `from`의 `set` 헤더 적용. 뒤 규칙이 앞 값을 덮어씀 |
| `assets.immutable` | 이전 운영 릴리스 자산 유예 서빙에 포함할 경로 패턴 |

경로 패턴은 `/`로 시작하며 `:name`은 한 segment, 마지막 segment인 `*`는 나머지
경로를 캡처한다. rewrite·redirect 대상에 같은 `:name` 또는 `*`를 사용할 수 있다.
예를 들어 `/docs/:page` → `/guides/:page.html`은 `/docs/start`를 `guides/start.html`로
조회한다. rewrite는 다시 규칙 목록을 순회하지 않는 한 번의 파일 조회다. 동적 대상은
실제 파일과 일치하는 대상이 하나 이상 있어야 하며, 요청 시 대상 파일이 없으면 404다.

redirect는 사이트 내 절대 경로만 허용한다. 기본 상태는 302이며 301·302·307·308을
지원한다. 외부 URL·query가 포함된 대상·경로 탈출·redirect 순환은 거부한다.
redirect의 출력 패턴이 다른 redirect의 입력과 겹치면 의존 관계로 검사하므로,
동적 캡처 값에 따라 종료할 수 있는 설정도 순환 가능성이 있으면 보수적으로 거부한다.
redirect 응답은 원래 요청의 query를 유지한다. 기본 `preserve`도 디렉터리 index를
찾은 `/guide`를 `/guide/`로 정규화한다.

SPA fallback은 HTML 탐색 요청에만 적용한다. Accept와 Sec-Fetch-Dest를 확인하며
누락 시 확장자가 없거나 HTML인 경로를 탐색으로 취급한다. `/assets/*` 같은 정적 자산
경로를 `exclude`에 넣어 없는 JS·CSS에 HTML이 응답되지 않도록 설정한다. custom 404는
HEAD에서 본문을 생략하고 Range·조건부 요청에도 404 상태를 유지한다.

응답 헤더는 CSP·Cache-Control 등을 설정할 수 있다. Content-Type·Content-Length·
ETag·Location·Set-Cookie·연결 관련 헤더처럼 서버가 관리하는 값과 CR/LF는 거부한다.
`X-Content-Type-Options`는 `nosniff`만 허용한다. 기본 파일 응답은
`Cache-Control: no-cache`이며 불변 자산의 긴 캐시는 직접 설정한다. 헤더 규칙은
404·redirect에도 적용되므로 긴 캐시를 설정할 때는 해당 경로의 오류 응답도 고려한다.

배포 전 로컬에서 동일한 검증기와 resolver를 실행한다. Storage 설정이나 자격 증명은
필요 없다. `--navigation=false`는 위치 인자 앞에 쓴다.

```sh
go run ./cmd/page routes validate ./public
go run ./cmd/page routes test ./public /docs/start
go run ./cmd/page routes test --navigation=false ./public /assets/missing.js
```

`test`는 최종 파일 `Path`, HTTP `Status`, `Redirect`, `Headers`, 처리 `Action`을
JSON으로 출력한다. pages.json이 없을 때도 기본 정적 파일 규칙을 검사할 수 있다.

## 배포 제어

운영 배포를 변경하는 명령은 Storage의 `control.json`에 의도를 저장한다. Git sync가
이를 읽어 자기 소유 사이트에 반영하고 `site.json`을 교체한다. 소스 정책과 GC를
한 소유자에서 직렬 처리하므로 별도 CLI가 삭제 중인 릴리스를 공개하지 않는다.
각 소스·사이트에는 활성 writer를 하나만 실행한다.

```sh
go run ./cmd/page releases foo
go run ./cmd/page promote foo RELEASE --wait 90s
go run ./cmd/page rollback foo --wait 90s
go run ./cmd/page rollback foo RELEASE
go run ./cmd/page pin foo
go run ./cmd/page pause foo
go run ./cmd/page resume foo
go run ./cmd/page remove foo
```

| 명령 | 저장하는 의도 |
| --- | --- |
| `releases SITE` | 보존 중인 릴리스의 ID·SHA·운영 여부·자산 만료 시각 조회 |
| `promote SITE RELEASE` | 완성된 같은 사이트·레포의 릴리스를 운영으로 지정하고 고정 |
| `rollback SITE [RELEASE]` | 지정 릴리스, 생략하면 운영 이력 중 아직 보존된 직전 릴리스로 고정 |
| `pin SITE [RELEASE]` | 지정 릴리스, 생략하면 현재 운영 배포 고정 |
| `pause SITE` | 현재 운영 배포를 유지하고 자동 전환 일시 중지 |
| `resume SITE` | 고정·일시 중지·철거를 해제하고 소스 정책에 따른 자동 전환 재개 |
| `remove SITE` | 운영·preview 공개를 중단하고 재발견되어도 다시 게시하지 않도록 유지 |

`RELEASE`는 Git SHA가 아닌 `releases` 출력의 내부 ID다. 고정과 pause 중에도
선택한 preview는 갱신한다. promote·rollback·pin은 resume 전까지 유지된다. 이력은
최근 운영 릴리스 ID를 최대 32개 기록하며, 이력만으로 GC를 막지는 않는다.
이미 수집된 릴리스로는 rollback할 수 없다.

명령은 기본적으로 요청 저장 직후 JSON을 출력한다. `controlApplied: false`이면
소유 sync가 아직 반영하지 않은 상태다. `--wait 90s`는 적용 확인까지 기다리며
시간이 지나도 저장한 요청은 유지된다. 비활성 sync의 요청은 대기 상태로 남는다.
제어 의도와 게시 상태는 `status`의 `control`에서도 볼 수 있다. 데이터 평면은 소유 sync가
반영한 사이트 메타데이터를 읽는다. 같은 `run` 프로세스에서는 사이트 게시 완료 알림으로
서빙을 갱신한다. 별도 프로세스의
변경이나 놓친 알림은 `refresh_interval`에 따라 재확인한다.

`--config`, `--source`, `--wait`는 명령의 위치 인자 앞뒤에 둘 수 있다. `--source`는
사이트 소유 ID를 검증하며 생략하면 기존 소유자를 사용한다. 제어 API는 별도 인증
계층을 추가하지 않으므로 이 CLI의 Storage 쓰기 자격 증명을 운영 권한으로 관리한다.

소유 sync는 새로운 제어 의도를 GitHub 조회 전에 반영할 수 있다. GitHub 장애 중에도
보존된 릴리스의 고정·일시 중지·공개 중단 요청을 처리한다. resume 뒤 최신 소스
배포는 다음 성공한 GitHub 조회에 따라 결정된다. 대상이 요청 저장과 반영 사이에
사라지면 기존 공개 상태를 유지하고 요청은 미적용 상태로 남는다. `status`에
`requested release is no longer retained`가 표시되면 보존된 대상으로 다시 요청한다.

## preview와 보존

branch/tag 별칭은 해당 ref의 최신 성공 배포를 가리킨다. 설정이 있지만 새 배포가 실패하면
이전 성공 배포를 유지한다. 설정 파일이 없는 커밋의 preview는 제외한다. commit 별칭은 전체 SHA에 고정되며 같은 snapshot은 공유한다.
기본 `preview_alias_mode: qualified`는 `b-`, `t-`, `c-` 종류 접두사, 안전한 slug와
해시로 별칭을 구성한다. 원래 ref와 전체 SHA는 metadata에 남는다. 다음 명령은 Storage만 읽어 사이트·운영 URL과
preview별 ref·SHA·정확한 URL을 JSON으로 출력한다. HTTP/gRPC 서버가 실행 중일
필요는 없다.

```sh
go run ./cmd/page status --config examples/github.yaml
```

출력 URL은 외부 TLS 종료를 전제한 HTTPS 주소다. 로컬 HTTP 개발 환경에서는
출력된 hostname을 `Host` 헤더에 넣어 요청한다.

```sh
curl -H 'Host: foo.example.com' http://127.0.0.1:8080/
```

flat URL은 `<별칭>--foo.example.com`, nested URL은 `<별칭>.foo.example.com`이다.
기본 모드는 길거나 변환 결과가 같은 이름을 해시가 포함된 길이 제한 규칙으로 구별한다.

서버 설정을 `preview_alias_mode: tag-first`로 바꾸면 branch/tag는 ref 종류와 해시를
생략한다. `refs/heads/feat/test`는 `feat-test--foo.example.com`,
`refs/tags/v0.1.0`은 `v0-1-0--foo.example.com`으로 제공한다. ref 이름을 소문자로
바꾸고 구두점은 하이픈 하나로 합친다. 같은 주소에 게시된 tag가 있으면 tag를
선택하고, 없으면 branch를 선택한다. tag가 보존 정책에서 제거되면 다음 서버
갱신 때 같은 주소가 branch로 전환된다. 원격 GitHub의 ref를 요청마다 조회하지 않는다.
소스 조회가 실패하면 마지막으로 성공한 게시 상태를 유지한다.

같은 종류의 여러 ref가 같은 주소로 변환되면 그 짧은 주소는 제공하지 않는다.
tag끼리 모호한 경우 branch로 대신 제공하지 않는다. DNS 길이 제한을 넘거나 다른
사이트의 운영 주소·기존 별칭 주소와 충돌해도 짧은 주소를 제공하지 않는다.
`status`는 선택한 짧은 URL과 commit URL을 `previews`에 출력하고, 짧은 주소를 쓰지
못한 ref는 이유와 qualified URL을 `previewProblems`에 출력한다. 종류 접두사·해시가
있는 qualified branch/tag 주소와 commit 주소도 제공한다. 이 설정은 URL
선택만 바꾸며 ref 보존 정책과 Storage metadata 형식은 바꾸지 않는다.

현재 운영 배포, 선택 branch/tag의 최신 성공 배포와 최근 N개 선택 커밋의 배포를
보존한다. branch를 유지한다고 모든 과거 배포를 영구 보존하지 않는다. 정책에서
제외된 preview는 공개 참조에서 제거하므로 파일이 남아 있어도 서빙하지 않는다.
미게시·만료 URL 요청은 GitHub 다운로드를 유발하지 않는다.

참조 제거 시각을 Storage에 기록하고 `gc_grace` 이후 자기 소유이며 현재 운영·다른
별칭·만료 전 자산 유예에서 참조하지 않는 배포만 삭제한다. 부분 삭제 실패와 재시작 뒤에는 다음 성공한
동기화에서 이어서 처리한다. 조회 실패·권한 오류·불완전한 pagination을 빈 보존 집합으로
취급하지 않는다.

저장소 삭제·이름 변경·소스 설정 제거는 기존 게시물을 자동 삭제하지 않는다.
`remove`로 명시적으로 공개를 중단한 사이트는 tombstone을 남겨 재발견에 따른 복원을
막는다. 소유 sync는 GitHub가 응답하지 않아도 그 사이트의 보존·GC를 진행할 수 있다.
자산 유예도 제거되며 `gc_grace`가 지난 자기 릴리스를 수집한다. 재사용하려면
`resume`하고 sync를 실행한다. 소스 설정 자체를 제거하면 해당 소유 sync의 GC도 멈춘다.

## 배포 전환 시 자산

운영 HTML을 교체해도 이미 열린 브라우저는 이전 HTML이 가리키는 JS·CSS·이미지를
추가 요청할 수 있다. 전환 시 이전 **운영** 릴리스에 자산 lease를 남겨 이 요청을
처리한다. 기간은 소스의 `asset_retention`이며 서버는 요청마다 만료를 확인한다.

이전 릴리스의 `pages.json`에서 `assets.immutable`로 선언한 실제 파일만 대상이다.
HTML·XHTML·pages.json은 확장자와 MIME을 검사해 제외한다. 운영 호스트에서 현재
파일을 찾지 못했을 때, SPA fallback 또는 404 대신 만료 전 이전 자산을 조회한다.
명시적인 rewrite·redirect가 있으면 그 규칙을 우선한다. preview 호스트에는 이전
운영 자산을 추가하지 않으며 선택되지 않은 preview 릴리스를 되살리지 않는다.

`/assets/app.a1b2.js`처럼 콘텐츠 해시를 파일명에 포함한다. 교체되는 운영 릴리스와 lease가
남은 이전 릴리스가 불변으로 선언한 URL에 다른 바이트나 MIME을 게시하거나, 그 URL을
redirect하거나, 없는 대상 또는 다른 콘텐츠로 rewrite하는 전환은 거부한다.
고정·rollback도 같은 검증을 통과해야 한다.
`assets.immutable`을 선언하지 않은 이전 일반 파일·HTML은 새 운영 릴리스로 전환한
뒤 서빙하지 않는다.

자산 lease가 끝나면 서빙을 중단하고 공개 참조가 없는 릴리스를 GC 대상으로 삼는다.
객체가 아직 Storage에 남아 있어도 만료된 자산을 응답하지 않는다. `gc_grace`는
서빙 metadata 재조회와 진행 중 다운로드를 위한 별도의 삭제 유예다.

## 변경 알림과 재확인

`refresh_interval`의 기본값은 5분이다. 서빙 프로세스는 시작 시 사이트 목록을 읽어
호스트·사이트·소유자·저장소 ID의 작은 인덱스를 만든다. 같은 프로세스에서 `site.json`
저장이 성공하면 알림으로 이를 다시 확인한다. 5분 주기 조회는 알림 유실이나 다른
프로세스에서 추가한 사이트·preview 호스트를 발견하는 복구 경로다. 이 조회는 릴리스를
읽거나 라우팅 엔진을 컴파일하지 않는다.

HTTP 요청은 작은 사이트·릴리스 메타데이터와 컴파일한 라우팅, 요청 경로의 `index/` 샤드를
재사용한다. 본문과 전체 파일 목록은 캐시하지 않는다. 기본 설정은 다음과 같다.

```yaml
metadata_cache:
  ttl: 5m
  memory_bytes: 4194304
  disk_bytes: 67108864
  directory: /tmp/page-cache
```

`ttl`은 마지막 접근 후 유휴 시간이다. 기본 5분이며 hit가 발생하면 연장한다.
유휴 TTL이 지나면 메모리에서 제거하며 이 작업은 Storage 요청을 만들지 않는다.
다음 요청은 디스크 캐시를 읽고 두 계층에 모두 없을 때만 origin을 조회한다.
Site ETag를 요청 중에 HEAD로 재확인하지 않는다. 같은 키의 동시 miss는 하나로 합친다.

사이트 변경 확인은 게시 알림과 기존 5분 background 재조회가 담당한다. 로컬 게시가
성공하면 새 요청 전에 mutable 캐시를 무효화한다. 정기 조회는 현재 사이트 메타데이터를
가져와 디스크 캐시를 갱신하고 호스트 인덱스를 교체한다. 디스크 캐시의 오래된 사이트가
게시 무효화나 정기 조회 뒤 다시 노출되지 않도록 해당 사본도 함께 무효화한다.

완료된 `serving-v2.json`과 해석한 라우팅은 소유자·사이트·릴리스 ID·사이트 게시 시각으로
재사용한다. `index/` 샤드는 릴리스 생성 시각으로 묶어 불변 캐시에 둔다. 같은 Git 커밋이 GC 후
재게시돼도 새 descriptor와 샤드를 함께 읽는다. 파일 경로 후보의 샤드만 조회하고, 선택된
본문을 blob에서 스트리밍하며 SHA-256 ETag를 유지한다.
이전 운영 자산의 lease 만료는 캐시와 무관하게 요청마다 검사한다.

메모리 캐시는 LRU이며 기본 4 MiB의 계산된 비용 상한을 둔다. 비용에는 encoded JSON과
해석한 객체의 보수적인 추정치가 포함되며, 실제 Go heap·프로세스 RSS 상한을 뜻하지 않는다.
메모리에서 밀려난 데이터는 로컬 디스크의 2차 캐시에서 다시 읽는다. 디스크 hit는 origin 재확인 없이 메모리로 올린다. 디스크 캐시는
저장소 namespace별 기본 64 MiB이며 용량 압박에 따라 오래된 항목을 제거한다. 앱 파일 수·보존 릴리스 수 전체를
메모리에 올리지 않고 활성 메타데이터만 상한 안에서 보관한다.

디스크 파일은 임시 파일과 rename으로 교체하고 저장소 namespace·키·checksum을 검사한다.
손상·누락·디스크 쓰기 실패는 origin 조회로 복구한다. origin 조회 실패는 503을 반환한다. `directory: ""`이면 디스크 캐시를 끈다.
컨테이너에서는 cache 디렉터리를 쓰기 가능한 디스크 기반 `emptyDir`로 마운트할 수 있다.
재시작 시 캐시가 사라져도 Storage에서 복구하므로 PVC가 필요하지 않다.

5분 인덱스 재조회는 릴리스 전체를 읽거나 라우팅을 미리 컴파일하지 않는다. 실패하면 이전
호스트 인덱스를 유지하고 1·2·4초 간격으로 최대 세 번 재시도한다. sync와 읽기 전용 API는
이 서빙 캐시를 우회하며, 게시 검증·GC·조회 작업 중 전체 manifest를 일시적으로 읽을 수 있다.
`gc_grace`는 background 재조회 주기와 진행 중 다운로드 시간을 충분히 넘도록 설정한다.

GitHub 이벤트로 소유 sync를 깨우려면 `run` 또는 지속 실행하는 `sync`에 별도 listener를 켠다.

```yaml
webhook_listen: ":8081"
webhook_secret: "${GITHUB_WEBHOOK_SECRET}"
```

listener는 기본적으로 꺼져 있다. `webhook_secret`을 생략하면 같은 이름의 환경 변수
`GITHUB_WEBHOOK_SECRET`을 사용하며, listener를 켤 때 비어 있으면 시작을 거부한다.
`page config`는 이 값을 가린다. `serve`와 `sync --once`는 webhook listener를 열지 않는다.

GitHub 저장소 또는 조직 webhook에 다음을 설정한다.

- URL: 외부 HTTPS reverse proxy가 webhook listener로 전달하는 `/webhooks/github`.
- Content type: `application/json`.
- Secret: 서버의 `GITHUB_WEBHOOK_SECRET`과 같은 값.
- Events: `push`, `create`, `delete`, `repository`. 생성 시 `ping`도 지원한다.

receiver는 원문 body의 `X-Hub-Signature-256` HMAC-SHA256을 확인하고 2 MiB를 넘는
body는 거부한다. 설정한 owner·저장소 이름 규칙에 맞는 이벤트는 해당 저장소만 동기화한다.
GitHub에서 그 저장소의 현재 ID·소유자·이름을 다시 확인하고 manifest·ref 정책을 적용한다.
payload의 SHA나 파일을 직접 게시하지 않으며 다른 저장소의 ref·게시 상태·GC를 조회하거나
갱신하지 않는다. 서명 검증 방식은 [GitHub 공식 안내](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries)를 따른다.

알림은 상태를 다시 읽으라는 힌트이며 같은 저장소의 중복은 합쳐 처리한다. 서로 다른 저장소의
알림과 실행 중 들어온 알림은 각각 후속 실행을 위해 남긴다. 실패 재시도도 실패한 대상만 처리한다.
GitHub 이벤트를 놓치거나 너무 커서 거부했을 때는 소스의 `poll_interval` 전체 탐색으로 복구한다.
이 주기와 서빙의 `refresh_interval`은 별개다.

같은 Catalog에서 기록한 제어 의도는 소유 sync의 제어 반영만 깨우고 GitHub 전체 탐색을
실행하지 않는다. 별도 CLI 프로세스가 쓴
`control.json`은 소유 sync의 다음 polling에서 적용한다. `sync`와 `serve`를 별도 프로세스로
운영하면 게시 알림도 공유되지 않으므로 새 사이트·preview 호스트는 다음
`refresh_interval`에 발견한다. 이미 알고 있는 호스트의 배포 전환·삭제·비활성화는 5분
background 재조회로 확인한다. 프로세스 사이 호스트 추가 알림 전달은 별도 연결이 필요하다.

외부 proxy는 webhook의 정확한 경로만 listener로 전달한다. 정적 사이트·gRPC 관리 경로는
이 webhook 경로에 포함하지 않는다. `gc_grace`는 알림을 놓쳤을 때의 서빙 재확인 주기와
조회·진행 중 다운로드 시간을 넘도록 설정한다.

## 누가 볼 수 있는가

### 사이트의 규칙

사이트 저장소의 `page.yaml`에 `access`를 적는다([예시](../examples/manifest.yaml)).

```yaml
access:
  inherit: false                    # 선택, 기본 true
  allow:
    - email: alice@example.com
    - email: "*@partner.example"
    - group: acme-partners
    - account: github:12345
    - email: bob@example.com
      issuer: guests
    - account: github:12345
      issuer: guests
```

- 허용 규칙만 있다. 어느 규칙에도 맞지 않는 요청은 거부하며 deny는 없다.
- 규칙은 `email`, `group`, `account` 중 정확히 하나다. `issuer`를 붙이면 그 이름의
  issuer가 발급한 토큰에만 적용한다.
- 주소는 대소문자를 구분하지 않는다. wildcard는 `*@domain` 하나뿐이며 그 밖의 `*`는
  잘못된 규칙이다. `email` 규칙은 토큰의 `email_verified`가 `true`일 때만 맞는다.
- `account`는 provider의 계정 `<provider>:<subject>`다(`github:12345`: GitHub의 12345번 계정).
  토큰의 `identities`에 같은 문자열이 있으면 맞는다. 문자열 전체를 그대로 비교하며 대소문자,
  wildcard, 앞뒤 공백 정리는 없다. subject에는 `:`가 있어도 되고 맞출 때 나누지 않는다.
  비어 있거나, 공백·제어 문자가 있거나, 256바이트를 넘거나, 첫 `:`의 앞뒤 중 하나가 비면
  (`github:`, `:1`, `github`) 잘못된 규칙이다.
- `inherit: false`면 배포의 공통 허용을 적용하지 않는다. 규칙 없이 `inherit: false`만
  두면 아무도 볼 수 없다. 오류가 아니라 그 뜻이다.
- `hosts`는 [다른 도메인의 이름](#다른-도메인의-이름)에서 다룬다.

사이트를 다스리는 규칙은 운영 ref(기본 브랜치 또는 설정한 `branch`) head의 것이며 운영
호스트와 모든 preview에 함께 적용한다. head를 읽는 sync 패스마다 `site.json`의 `declared`에
그 커밋과 함께 기록한다. pin·promote·rollback은 제공하는 릴리스만 바꾸고 규칙은 그대로 둔다.
운영 배포를 고정한 중에도 head의 새 규칙은 바로 적용된다. head를 읽지 못한 패스와 배포 파일이
없는 head는 이전 규칙을 유지한다.

head의 `access`가 잘못되면 잘못된 배포 파일처럼 그 저장소의 패스가 실패하고 사이트는 규칙을
포함한 마지막 상태를 유지한다. 다른 branch·tag·커밋의 `access`는 해석하지 않으므로 branch가
자기 사이트의 게시를 멈추게 할 수 없다.

### 서버 설정

```yaml
access:
  issuers:
    - name: staff                         # 규칙의 `issuer:`가 가리키는 이름
      issuer: https://sso.example.com     # 토큰의 `iss`. 키는 discovery로 찾는다
      audience: gateway                   # 토큰의 `aud`에 있어야 한다
      header: Authorization               # 토큰 위치. 기본값이며 `Bearer <jwt>`
      on: [base]                          # 이 issuer의 토큰을 받는 listener. 기본은 둘 다
      allow:                              # 이 issuer로 로그인한 사람의 공통 허용
        - email: "*@example.com"
    - name: guests
      issuer: https://guests.example.io
      audience: gateway
      on: [hosts]
      jwks: http://issuer.internal:4444/.well-known/jwks.json   # 선택. 키의 위치, discovery 없음
  public: [welcome]                       # 로그인 없이 제공하는 사이트
```

`on`은 `base`(기본 listener)와 `hosts`([두 번째 listener](#다른-도메인의-이름)) 중 이 issuer의
토큰을 받는 곳이며 생략하면 둘 다다. issuer가 `on`에 없는 listener에서 그 토큰은 설정하지 않은
issuer의 토큰처럼 `401`이며, 키를 쓰거나 가져오지 않는다.

스크립트에서 Roster 키로 접근할 사이트는 서버의 `access.door`로 지정할 수 있다.
기본 listener의 운영 호스트에 한해 Door가 서명한 요청을 별도로 검증한 후
같은 사이트 규칙을 적용한다. 아래 OIDC의 시간 허용과 토큰 캐시는 이 요청에 적용되지 않는다.
[설정과 검증 규약](door.md)을 참고한다.

`jwks`를 적으면 그 issuer에는 discovery를 하지 않고 키를 그 주소에서 가져온다. issuer의 공개
이름이 tunnel이나 CDN을 거쳐 나가 서버에서는 닿지 않지만 issuer의 키 endpoint가 같은 내부
네트워크에 있을 때 쓴다. 키를 가져오는 간격·갱신·시작 시 요청·오류는 discovery로 찾은 키와 같고,
토큰의 `iss`는 여전히 `issuer`와 정확히 같아야 한다. `http`·`https` URL만 받으며 `http`도
받는다. 그 주소에서 답하는 쪽이 누가 누구인지 정하므로 배포 자신의 네트워크 안의 주소여야 한다.
서빙을 시작할 때 issuer마다 키를 어디서 가져오는지(`discovery` 또는 그 주소) 로그에 남긴다.

[전체 예시](../examples/access.yaml). `header`가 `Authorization`이 아니면 값은 토큰 자체이거나
`Bearer <jwt>`다. 토큰의 `iss`로 issuer를 고르고 그 issuer의 키로만 서명·`iss`·`aud`·`exp`를
검증한다(`github.com/coreos/go-oidc/v3`, 서명은 go-jose). `exp`와 `nbf`에는 시계 차이 30초를
허용한다. 읽는 claim은 `email`, `email_verified`, `groups`(문자열 목록, 없으면 빈 목록),
`identities`(문자열 목록. 없거나 문자열 목록이 아니면 없는 것으로 보며 토큰의 오류는 아니다)다.
issuer의 공통 허용(`allow`)도 사이트의 규칙과 같은 목록이라 `account` 규칙을 쓸 수 있고 시작할 때
같이 검증한다.

- 서빙을 시작하면 issuer마다 discovery와 키를 background에서 한 번 요청한다. 시작을 막거나
  실패시키지 않는다. 실패하면 다음 토큰이 올 때 다시 요청하되 30초에 한 번을 넘지 않는다.
  issuer에 닿지 않아도 page는 시작하고 public 사이트를 제공한다.
- 키는 page가 직접 보관한다. 보관한 `kid`의 토큰은 그 키로만 검증하고 결과와 무관하게 아무것도
  가져오지 않는다. 보관하지 않은 `kid`의 토큰은 issuer당 30초에 한 번까지만 키를 다시 가져오며
  동시 요청은 한 번의 요청을 함께 기다린다. 그 사이에는 보관한 키로 답한다(`401`). 마지막 키
  요청이 실패했고 맞는 키가 없으면 `503`이다. 보관한 키가 1시간보다 오래되면 다음 토큰이 background
  갱신을 시작하고 그 요청은 보관한 키로 답한다.
- 닿지 않는 issuer는 issuer마다 1분에 한 번만, 그동안 거부한 요청 수와 함께 로그에 남긴다.
- 검증한 토큰은 만료(허용 차이 포함)까지 digest로 최대 4096개 기억하므로 같은 토큰의 요청마다
  서명을 다시 확인하지 않는다.

### 요청 판정

호스트를 모르면 지금처럼 `404`이며 토큰을 보기 전에 정한다. 그다음 사이트 기록으로 판정한다.

- `public`에 있는 사이트는 운영 호스트와 [가진 이름](#다른-도메인의-이름)에서만 토큰 없이
  제공한다. 그 사이트의 preview는 다른 사이트와 같이 토큰을 요구한다.
- 그 밖에는 토큰을 검증하고, 사이트 규칙이 맞거나 `inherit: false`가 아닐 때 그 issuer의 공통
  허용이 맞으면 제공한다. 이전 운영 릴리스의 불변 자산, HEAD와 Range도 같은 판정을 따른다.
- 토큰이 없거나 형식이 잘못되었거나 만료되었거나 설정하지 않은 issuer의 것이거나 검증에
  실패하면 `401`과 `WWW-Authenticate: Bearer`, 본문 `sign-in required`다.
- 토큰은 유효하지만 맞는 규칙이 없으면 `403`, 본문 `not allowed to see this site`다.
- 토큰 issuer의 키를 얻지 못하면 `503`, 본문 `identity provider unavailable`이다.
- issuer를 하나도 설정하지 않으면 지금처럼 제공한다. 다만 `access`를 적은 사이트는 누가
  요청하는지 알 수 없으므로 `503`, 본문 `site access cannot be checked`이며 `page status`의
  `access.problem`에 이유를 표시한다. issuer를 하나라도 설정하면 public이 아닌 모든 사이트에
  토큰이 필요하다.

issuer를 설정한 배포에서 public이 아닌 사이트의 응답은 공유 캐시에 저장되지 않도록
`Cache-Control`을 `private`으로 만든다. `pages.json`이 지정한 `public`과 `s-maxage`는 지우고
나머지 지시어는 둔다. public 사이트의 헤더는 그대로다. 거부 응답은 `Cache-Control: no-store`다.

`page status`는 사이트마다 `access`에 head가 선언한 규칙(`declared`: `inherit`, `allow`)과
그 커밋(`revision`), 배포가 public으로 정했는지(`public`), 제공하지 못하는 이유(`problem`)를 표시한다.
`allow`의 규칙은 매니페스트와 같은 키(`email`, `group`, `account`, `issuer`)로 보인다.

### 계정 규칙과 identity provider

사이트 규칙을 쓰는 사람은 대개 배포 뒤의 identity provider를 보지 못한다. group은 그 provider의
말이고, 주소와 provider의 계정은 양쪽이 같은 이름으로 부를 수 있다. `account` 규칙이 맞으려면
배포가 다음을 준비한다.

- identity provider는 ID token의 `identities` claim에 그 사람의 계정을 `<provider>:<subject>`
  문자열의 목록으로 넣는다. `<provider>`는 identity provider가 그 연결(예: GitHub 로그인)을 부르는
  이름이고 `<subject>`는 그 provider가 계정을 부르는 값이다. 사이트 관리자와 identity provider
  관리자가 같은 이름을 적는다.
- 앞단 gateway는 그 claim을 싣는 scope를 identity provider에 요청하고 그렇게 받은 토큰을 page에
  넘긴다. claim이 없는 토큰에는 어떤 `account` 규칙도 맞지 않는다(`403`).
- subject는 handle이 아니라 바뀌지 않는 계정 번호여야 한다. handle은 주인이 바뀔 수 있고, handle을
  적은 규칙은 그 이름을 다음에 가져간 사람을 허용한다.

### 배포 순서와 앞단 gateway

page 앞의 gateway는 로그인한 사람의 ID token을 설정한 헤더로 넘겨야 하고, 토큰이 만료되기 전에
갱신하거나 다시 로그인시켜야 한다. gateway는 `401`만 로그인으로 바꾸고 `403`은 그대로 전달한다.
`403`은 이미 로그인한 사람에 대한 page의 답이라 로그인으로 돌리면 반복된다. 이 변경 이전의
`serve`는 사이트의 `access`를 모르고 모두 제공하므로, `serve`(또는 `run`)를 먼저 올린 뒤 사이트가
`access`를 선언하게 한다.

`account` 규칙도 같다. 이 규칙을 모르는 `serve`·`sync`·`page status`는 그것을 담은 `site.json`을
잘못된 기록으로 읽고 그 사이트를 제공하지 않으므로, 모두 먼저 올린 뒤 사이트가 `account`를 적게 한다.

이전 build가 읽지 못하는 `site.json`(새 build가 쓴 모르는 종류의 규칙, 저장소에서 손상된 기록)은
그 사이트만의 문제다. 그 사이트는 목록에서 빠지고 제공하지 않는다. 운영 이름, 마지막 호스트 인덱스에
있던 preview 이름, 가진 다른 도메인의 이름은 지금처럼 `503`, 본문 `publication metadata unavailable`이다.
다른 사이트는 그 기록이 없는 것처럼 목록·호스트 인덱스·제공이 그대로이며 새 게시도 반영한다. 저장소의
목록·읽기 실패와 취소는 지금처럼 목록 전체의 실패다.

- 서빙은 인덱스를 갱신할 때마다 그 사이트의 이름과 이유를 한 번 로그에 남긴다. `page status`는 그
  사이트의 `recordProblem`에 이유를 보이며 종료 코드는 다른 문제처럼 0이다. 읽기 API는 그 사이트를
  목록에 넣지 않는다.
- sync는 그 기록을 다시 쓰지 않고, 그 사이트의 제어 의도를 적용하지 않으며, 릴리스·파일을 수거하지
  않는다. 남겨 둔다고 로그에 남기고 다른 저장소를 동기화한다. 그 기록은 새 build가 읽는다.
- 기록에서 `hosts`의 이름과 `since`가 읽히면 그 사이트는 [가진 이름](#다른-도메인의-이름)을 그대로
  가진다. 그것도 읽히지 않으면(JSON이 아닌 기록) 그 기록이 어떤 이름이든 가질 수 있으므로, 다시 읽힐
  때까지 어느 사이트도 다른 도메인의 이름을 갖지 않고 `hostProblems`에 그 이유를 보인다.

그러므로 serve·sync·status를 이전 build로 되돌려도 새 build가 쓴 기록의 사이트만 build가 따라올 때까지
제공되지 않고 다른 사이트는 그대로 안전하다.

## 다른 도메인의 이름

사이트는 `<사이트>.<base_domain>`에서 제공한다. base domain이 배포의 내부 네트워크에서만 닿는
경우처럼 일부 사이트를 다른 도메인의 이름으로도 제공하려면, GitHub Pages의 `CNAME`처럼 사이트가
저장소에 이름을 적고 배포가 받을 이름과 그 경로를 정한다.

```yaml
# 사이트 저장소의 page.yaml
hosts:
  - report.example.io
```

```yaml
# 서버 설정
hosts:
  listen: ":8082"                              # 두 번째 listener. 없으면 어떤 이름도 제공하지 않는다
  allow: ['^[a-z0-9-]+[.]example[.]io$']       # 사이트가 가질 수 있는 이름. 비우면 없다
```

[전체 예시](../examples/hosts.yaml).

- `hosts`는 소문자의 온전한 DNS 이름 목록이며 최대 8개, 같은 이름을 두 번 쓸 수 없다. 운영 ref
  head의 것만 읽으며 잘못되면 잘못된 `access`처럼 그 저장소의 패스가 실패한다.
- `allow`는 이름 전체에 맞춰야 하는 정규식이다(앞뒤에 `^`·`$`가 없어도 전체를 비교한다).
- 먼저 선언한 사이트가 이름을 가진다. sync는 head가 선언한 이름마다 처음 본 시각(`since`)을
  `site.json`에 남기고, head가 이름을 빼면 그 시각을 잊는다. 다시 선언하면 새 선언이다. 같은
  head를 다시 읽는 패스는 시각을 그대로 두므로 `site.json`을 다시 쓰지 않는다.
- 두 사이트가 한 이름을 선언하면 `since`가 이른 사이트가 갖고 같으면 사이트 이름 순서로 정한다.
  다른 사이트는 그 이름의 문제로 남는다. base domain과 같거나 그 아래의 이름(사이트와 preview의
  자리), `allow`가 받지 않는 이름도 그 이름의 문제다. 어떤 경우에도 호스트 인덱스 갱신은 실패하지
  않으며 다른 이름·사이트는 그대로 제공한다.
- 비활성화한 사이트는 운영 이름처럼 가진 이름을 유지하며 그 이름으로 아무것도 제공하지 않는다.
  이 build가 기록을 읽지 못하는 사이트도 가진 이름을 유지한다([배포 순서](#배포-순서와-앞단-gateway)).

두 번째 listener는 사이트가 가진 이름만 제공하며 그 사이트의 운영 배포다. 판정은 다른 요청과
같다([요청 판정](#요청-판정)). 사이트 규칙, issuer의 공통 허용, `public`을 따르고 토큰은 `on`에
`hosts`가 있는 issuer의 것만 받는다. `public` 사이트는 가진 이름에서도 토큰 없이 제공한다. 이전
운영 릴리스의 불변 자산도 운영 호스트에서처럼 제공한다. 가진 이름에는 preview가 없다.

| listener | 요청 호스트 | 응답 |
|---|---|---|
| 기본(`listen`) | `<사이트>.<base_domain>`, preview 이름 | 지금과 같다 |
| 기본(`listen`) | 사이트가 가진 이름 | `404` |
| 두 번째(`hosts.listen`) | 사이트가 가진 이름 | 그 사이트의 운영 배포 |
| 두 번째(`hosts.listen`) | `<사이트>.<base_domain>`, preview 이름, 그 밖의 이름 | `404` |

`hosts.listen`이 없으면 선언은 기록하고 `page status`에 보이지만 어디서도 제공하지 않는다.

`page status`는 사이트마다 가진 이름과 그 `since`(`hosts`), 갖지 못한 이름과 이유(`hostProblems`:
base domain 아래, 배포가 받지 않는 이름, 다른 사이트가 언제부터 가진 이름, `hosts.listen`이 없어
제공하지 않음)를 표시한다.

### 배포가 할 일

이름은 배포가 경로를 만들어야 닿으므로 사이트가 이름을 선언하는 것만으로는 아무것도 열리지 않는다.
배포는 `allow`에 받을 이름을 정하고, 받은 이름마다 다음을 준비한다.

- 그 이름의 DNS 레코드와 인증서(TLS는 page 밖에서 종료한다).
- 그 이름의 요청을 두 번째 listener로 보내는 경로. 기본 listener로 보내면 `404`다.
- public이 아닌 사이트라면 그 도메인의 로그인 gateway. base domain의 로그인 쿠키는 다른 도메인에
  전달되지 않으므로 그 도메인에서 로그인시키고, `on`에 `hosts`가 있는 issuer의 ID token을 설정한
  헤더로 넘긴다. [앞단 gateway](#배포-순서와-앞단-gateway)와 같이 `401`만 로그인으로 바꾼다.

이 변경 이전의 `serve`는 `hosts`를 읽지 않으므로 두 번째 listener를 연 page를 먼저 올린 뒤 경로를
만든다. 두 번째 listener를 인터넷에 열 때 그 앞에 둔 gateway가 다른 이름을 보내지 않게 한다.

## HTTP와 DNS/TLS

Host를 정확히 매칭하고 GET/HEAD, directory index, MIME, ETag/Last-Modified,
단일·multipart Range와 404를 지원한다. 한 요청은 하나의 release snapshot에 고정한다.
`Cache-Control: no-cache`로 재검증을 요구한다. 게시 알림과 `refresh_interval`에 따른
메타데이터 갱신은 [변경 알림과 재확인](#변경-알림과-재확인)을 따른다.

기존 DNS의 `*.example.com`을 HTTP 서버/LB로 연결한다. flat preview는 같은
`*.example.com` 인증서로 처리할 수 있다. nested preview는 앱별
`*.foo.example.com` DNS 설정과 해당 이름을 덮는 인증서를 준비하는 구성이 명확하다.
DNS와 TLS wildcard의 범위는 다르며 `*.example.com` 인증서는
`preview.foo.example.com`을 덮지 않는다.
[인증서 범위 참고](https://docs.aws.amazon.com/acm/latest/userguide/acm-certificate-characteristics.html)

사이트가 가진 다른 도메인의 이름은 두 번째 listener로 보내며 DNS·인증서도 배포가 준비한다
([다른 도메인의 이름](#다른-도메인의-이름)).

TLS는 기존 reverse proxy나 LB에서 준비한 인증서로 종료한다. 자체 TLS·인증서 발급
자동화와 DNS 응답 서버는 포함하지 않는다. GC 유예는 metadata 재조회 지연과 긴
다운로드 시간을 충분히 넘도록 설정한다.

gRPC API는 기본 loopback에서 제공하고 reflection으로 계약을 조회한다. 생성된
Site/Deployment Get/List를 구현하며 공개 인터넷용 인증 계층과 관리 콘솔은 포함하지 않는다.
정적 사이트의 접근 판정은 [누가 볼 수 있는가](#누가-볼-수-있는가)를 따른다.

## 개발 S3와 검증 범위

compose의 [Adobe S3Mock](https://github.com/adobe/S3Mock)은 개발·테스트용 S3 API
구현이며 확인한 image digest에 고정했다. 실제 AWS IAM·장애 동작과 모든 S3 호환
제품의 보장을 검증하는 것은 아니다.

```sh
./scripts/test-s3.sh
docker compose down       # 개발 데이터 volume은 유지
```

endpoint를 지정하지 않으면 스크립트가 compose의 S3를 시작하고 준비를 기다린다.
기존 테스트 endpoint를 사용할 수도 있다.

```sh
PAGE_TEST_S3_ENDPOINT=http://s3-test-host:19090 \
PAGE_TEST_S3_BUCKET=page-storage-test \
AWS_ACCESS_KEY_ID=page-dev \
AWS_SECRET_ACCESS_KEY=page-dev-secret \
./scripts/test-s3.sh
```

Docker daemon이 원격이면 `127.0.0.1`은 daemon 호스트와 개발 셸에서 서로 다르다.
그 환경에서는 필요한 네트워크에서만 접근할 bind 주소와 실제 daemon 호스트를 지정한다.

```sh
PAGE_S3_BIND=0.0.0.0 docker compose up -d s3
PAGE_TEST_S3_ENDPOINT=http://docker-host:19090 ./scripts/test-s3.sh
```

통합 테스트는 별도 prefix를 사용하며 버킷이 없으면 생성한다. 기본 `go test ./...`는
이 endpoint 통합 검증을 건너뛰고 메모리·HTTP protocol fixture·가짜 GitHub를 통한
반복 가능한 검증을 수행한다. 실제 AWS 계정과 실제 조직 배포 검증은 별도로 기록한다.

2026-10-25에는 고정한 S3Mock 이미지를 Docker로 실행하고, 직접 실행 및 compose의
named volume 구성 모두에서 `scripts/test-s3.sh`를 통과했다. 객체 읽기·쓰기·정보 조회,
Range, 목록 pagination과 삭제 계약을 HTTP S3 API에 대해 확인했다. 이 기록에는 실제
AWS 계정이나 실제 GitHub 조직의 배포 검증이 포함되지 않는다.

`TestMVPWithS3`는 GitHub API fixture에서 실제 sync 명령을 실행해 S3에 게시하고,
별도 데이터 평면의 운영·commit preview 응답, 새 커밋 전환, 소스 실패 시 기존 서빙,
preview 공개 중단과 GC, `status` 조회까지 검증한다. 같은 S3 endpoint를 사용하는
CI와 `scripts/test-s3.sh`에 포함한다.

## 후속 범위

OCI sync, 다른 Git forge, FS/CephFS backend, 외부 redirect·proxy,
임의 revision의 요청 시 게시, 공유 blob 중복 제거, 복수 소유자, SaaS·관리 콘솔과
분산 전역 일관성은 포함하지 않는다. OCI 추가 시에는 OCI 고유의 tag/digest와 정책을
구현하고 공통 게시·Storage·서빙 경계에 연결한다.
