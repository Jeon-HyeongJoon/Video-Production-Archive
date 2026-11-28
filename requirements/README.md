# 요구사항과 실행 가능한 명세

## 1. 단일 기준

[`catalog.json`](catalog.json)이 제품 요구사항의 단일 기준이다. 각 항목은 다음을 가진다.

- 변경하지 않는 요구사항 ID와 소유 설계 영역
- 한 가지 관찰 가능한 업무 결과
- 구체적인 Given / When / Then
- `implemented` 또는 `planned` 상태
- `unit`, `integration`, `acceptance` 테스트 수준
- 구현된 경우 정확한 테스트 파일과 함수 이름

`implemented` 요구사항의 테스트 함수 바로 위에는 `// Requirement: XXX-000` 주석을 둔다. [`cmd/reqcheck`](../cmd/reqcheck/main.go)는 카탈로그와 Go AST를 비교하여 구현 요구사항과 테스트가 정확히 1:1인지 확인한다.

[`semantic-lock.json`](semantic-lock.json)은 ID별 Design/Statement/Given/When/Then/status/level의 SHA-256 지문이다. 테스트 파일 이동은 지문을 바꾸지 않지만 업무 의미 변경은 검사를 실패시킨다. 의미 변경을 검토한 뒤에만 `make requirements-lock`으로 갱신한다.

발화 분류는 `SPH-001` 실제 음향 모델 인수, `SPH-002` 합본 시간축·패키지 개정, `SPH-003` Archivist·목적지 근거, `SPH-004` 미설치·오디오 부재 검증에 각각 연결한다. 실기기에서는 한국어 녹화의 자동 전사와 게시를 `APP-007`로 재검증한다. [분류 정책](../docs/design/17-source-classification-policy.md)

## 2. 상태와 테스트 수준

분류 YAML을 편집할 때 시작 검증은 `CFG-017`, 실제 역할·저장 결정은 `ORG-032`, 이미 접수한 작업의 재현은 `ORG-033`, 기존 행사에 대한 미리보기는 `ORG-034`로 각각 검증한다. `TST-003`은 예제와 테스트 기대가 어긋났을 때 수정할 항목을 찾을 수 있는지 확인한다. [운영자 예제와 적용 순서](../docs/design/17-source-classification-policy.md#운영자가-분류-규칙을-수정하는-방법)

| 값 | 뜻 | 카탈로그 규칙 |
|---|---|---|
| `implemented` | 현재 저장소에서 동작을 관찰할 수 있다 | 테스트 파일·함수와 정확히 한 개의 주석 테스트가 필수 |
| `planned` | 계약은 정했지만 필요한 Adapter나 실장비가 아직 없다 | 기준 브랜치는 테스트 참조와 주석 테스트를 두지 않음 |
| `unit` | Core의 규칙을 메모리에서 검증한다 | 외부 서비스 없이 반복 실행 가능 |
| `integration` | filesystem, SQLite, HTTP 같은 Adapter 경계를 검증한다 | 실제 경계 또는 충실한 테스트 인스턴스 사용 |
| `acceptance` | 운영체제·GPU·이동식 장치 등 실환경을 검증한다 | 격리된 전용 장비와 명시적 실행 절차 필요 |

`planned`는 테스트를 생략해도 된다는 뜻이 아니다. Adapter 또는 장비 준비 전의 정직한 상태 표시이며, 구현을 시작할 때 테스트 참조를 추가하고 `implemented`로 전환한다.

원본별 자동 렌더 규격과 노이즈 검토의 `ORG-019~029`, `RND-007`, `DSH-054`, `MCP-015`, `DSH-047`은 각 요구사항의 주석 테스트와 1:1로 연결되며 기본 검증에서 실행한다. [계약별 테스트](../docs/design/17-source-classification-policy.md#6-구현-순서와-인수)

목적지 검증·게시·실행 집계·Archivist 조회를 다루는 `ARC-021~025`, `DSH-046`, `MCP-014`는 각각 기본 검증의 통합 테스트 하나에 대응한다. [실행 방법과 1:1 대응표](../docs/design/18-destination-metadata.md#7-구현-순서와-인수)

`ORG-026`의 통합 테스트는 로컬 FFmpeg·ffprobe로 규격이 다른 두 VJ 컷과 VJ·PGM 혼합 폴더를 각각 개별 게시하고 Archivist의 경로·패키지 ID·원본별 검증 근거를 실제 영상·카탈로그와 대조한다. `ORG-029`의 분류 사례에는 단일 파일명 안의 VJ·PGM 충돌과 일반 촬영 단어 대조군이 있다.

`make test-operational`은 경량 운영 회귀 요구사항을 선택 실행한다. CI는 전체 테스트 기록에서 같은 목록의 실제 통과를 확인한다. [검증 기준](../docs/design/10-capabilities-observability.md) (`TST-002`).

작업 결과·실패 진단·드라이브 후보 요약·조회 전송 범위는 `DSH-048~051`, `LRH-025`, `MCP-016~017`에서 검증한다. [화면별 확인 순서](../docs/design/14-archive-workspace-ux.md#71-작업-결과와-확인-순서)

고정한 실행의 업무 결과·실패 시도와 재개 후 명령 영수증·카드 결정은 `MCP-018~019`의 Control·SQLite 통합 테스트에서 검증한다. 종료 Turn의 거절·관측 불가 호출은 `MCP-020`에서 대조한다. Windows Host 재시작 인수는 `LRH-011`에서 별도로 실행한다.

`MCP-021`은 드라이브 선택 없이 고정한 작업의 합본·녹화 완료 기록을 패키지 ID와 실제 영상 상대경로로 구별하고, 다른 실행의 결과가 섞이지 않는지 검증한다.

실패 작업을 정리하는 경로는 다음 네 가지 통합 테스트로 검증한다. 네 테스트 모두 `make test-operational`에 포함된다.

| 요구사항 | 관찰할 결과 |
|---|---|
| MCP-012 | 아키비스트가 작업을 선택하지 않은 상태에서도 미확인 실패 목록과 보관 결과 수를 조회한다. |
| MCP-022 | 사람이 정리를 요청하면 아키비스트가 방금 조회한 작업별 실패를 확인 처리하고 남은 건수를 다시 읽는다. |
| DSH-057 | 같은 요청을 재전송하거나 Control을 재시작해도 확인 기록은 한 번만 남는다. 실행 가능한 단계나 열린 HOLD가 남은 작업은 계속 표시된다. |
| DSH-037 | 확인한 실패는 작업 이력으로 이동하며, 같은 폴더에 남은 자막 품질 권고는 원래 근거로 연결된다. |

[아키비스트의 도구와 권한](../docs/design/11-archivist-host.md) · [작업 관리와 실패 이력](../docs/design/14-archive-workspace-ux.md)

## 3. 원자성 규칙

- 한 요구사항은 한 가지 실패 이유 또는 한 가지 업무 결과만 소유한다.
- 같은 결과의 경계값 여러 개는 하나의 table-driven 테스트에서 검증할 수 있다.
- 서로 독립적으로 바뀔 수 있는 결과는 요구사항과 테스트를 나눈다.
- private 구현이 아니라 상태, 오류, 명령 기록, 도메인 이벤트 또는 아티팩트를 관찰한다.
- mock 호출 횟수는 중복 실행 방지처럼 횟수 자체가 업무 결과일 때만 검증한다.
- 이벤트 이름만 확인하지 않는다. 수락 명령은 감사 문맥과 전후 리비전을, 거부 명령은 오류와 이벤트 부재를 함께 검증한다.
- 실제 장비가 필요한 요구사항도 고유 ID와 단일 acceptance 시나리오를 가진다.
- 커버리지 수치를 올리거나 우연한 내부 구현을 고정하기 위한 테스트는 추가하지 않는다. 테스트는 카탈로그의 관찰 가능한 결과만 검증한다.
- 실제 기술 경계의 제한이나 더 나은 설계가 확인되면 Adapter를 억지로 기존 문구에 맞추지 않는다. 근거를 검토한 뒤 소유 설계, 요구사항, semantic lock과 1:1 테스트를 같은 변경에서 함께 수정한다.
- 테스트 검증은 CI 결과만 완료 판정에 사용한다. CI runner는 코드 리비전·환경·테스트 이름·요구사항 ID·수준·결과·시간과 산출물 참조를 기계 판독 가능한 artifact로 누적한다. `TST-001`
- Core unit test의 결과는 runner가 기록한다. 운영 공통 증적은 Job·ArchiveRun Command, 인증된 MCP 도구, 브라우저 변경 작업, 관리형 Worker 배정과 완료 전달에 연결된다. `OBS-013~015`가 이 범위를 검증한다. 독립 미디어 실행과 실제 연산별 조립 인수는 `OBS-001` planned에서 추적한다.

## 4. 이벤트 스토밍에서 내려온 계약

[`08-event-storming.md`](../docs/design/08-event-storming.md)의 명령 → 판정 → 이벤트 → 정책 흐름을 다음 테스트 계약으로 내렸다.

| 영역 | 요구사항 | 고정한 핵심 규칙 |
|---|---|---|
| Command와 Event | `CMD-001~010`, `PER-001~002` | 권한 선판정, 의미 기반 멱등성, 결정적 실패 receipt, Unit of Work, SQLite 원자성과 process-wide 연결 수명주기 |
| Step 실행 | `WFL-001~016` | 단일 상태 전이표, 최신 Approval 결정, ExecutionLease 배타성, fencing, 게시 후 복구, 실패 분류, 증거 기반 만료 실행 직접 복구 |
| Dispatch와 자원 | `RES-001~008`, `DSP-001~004` | 영속 ready queue, aging·Job 공정성, Worker 자원 판정, 활성 예약을 반영한 큐 admission·lease |
| 실행 경계 | `EXE-001~002`, `EXE-003`(planned) | shell 없는 인수 배열, 임시 출력 검증 뒤 게시. 개별 녹화·오디오 결과의 게시 중단 정산은 `EXE-004`이며 복합 게시 정산은 후속 통합 경계 |
| 아카이브 | `ARC-001~020`, `ARC-031` | 원본 불변, provenance, 결정적 manifest, 보관됨·확정됨 분리, DB 없는 복원, 아카이브 Storage 선택·확정, flat 결과 폴더·카탈로그 대조와 안전 여유를 포함한 용량 admission |
| 내용 검수 | `REV-001` | 대상 리비전의 추가 전용 ContentReview와 최신 결정 투영 |
| 알림 | `NTF-001~002` | 저장 이벤트 replay와 일시 metric 분리, SSE 재연결 |
| Archivist | `LRH-001~008`, `LRH-010~013`, `LRH-016`, `LRH-018~024`, `MCP-001~014`, `AGT-016~021`; `LRH-009`, `LRH-014~015`, `LRH-017`, `AGT-001~015`(planned) | 로컬 CLI Archivist 수직 경로, Codex app-server native thread 재개·승인 없는 터미널·파일·Skill·보조 Agent·Archive MCP bridge, 선택·작업 참조의 정상적인 미고정 조회, 선택 없는 시스템 전체 연결·자원·작업 집계와 정제된 실패 근거 조회, 실행 진단과 고정 작업의 실패 증적 상세 조회, CLI 실행 중 독립 Host heartbeat, 진행 증적 이상에는 증거 기반 만료 실행 직접 복구와 사후 검증을 허용하고 새 드라이브에는 제안만 하는 정책별 SYSTEM Turn, Windows 대화형 Host 자동 복구·Codex 로그인 필요의 Turn 단위 격리와 macOS의 단일 ChatGPT 인증 Profile·loopback 자체 LLM·제한 도구 루프. 실계정 전체 협업·실제 자체 LLM acceptance와 다계정 Provider Router·폴백·계정 health는 아직 제품 경로에 연결하지 않음 |
| 장치와 Worker | `DEV-006~016`, `WRK-001~019`, `CFG-008~014`, `CAN-001~005`; `DEV-001~005`, `DEV-015~016`(planned) | Worker별 논리 드라이브·Storage, 점진적 폴더 inventory와 분리 시 탐색 취소, lease 갱신, durable 완료 조정, typed 오류와 재시도별 영속 실패·구조화 진행 증적, 용량·보존 정책이 있는 Worker 로컬 process 실패 log, 취소 보상, 로컬 media toolchain과 단일 Windows runtime root. 연결 수명 디스크 인덱스와 분리 시 저장 공간 해제, 장치 포맷·eject lock은 후속 경계 |
| Archive Intake | `ORG-001~009`, `ORG-010`(planned), `ORG-011~026`, `MED-005~008`, `RND-004~006`, `QCT-003~004`, `AUD-004`, `TRN-005~007`, `TRN-011~013`, `PIP-007~009`, `APP-002~007`, `ARC-009~025`, `DSH-006~014`, `DSH-016`, `DSH-018~033` | ArchiveRun, 사람의 원본·아카이브·폴더 선택, Worker 검사, HOLD 분류 뒤 동일 실행 재개, 1단계 보관, 별도 2단계 STT, 전사 품질 확인 필요, 날짜·원본 기반 결과명, ArchiveRun 상위 작업과 하위 Job 상세 이동·기존 저장 데이터 복원·Job별 영상 정보 지연 펼침, 화면의 작업 PC·드라이브·에이전트를 모은 장비·에이전트, 작업의 독립 Job 생성, 도메인의 보관됨·확정됨과 화면의 저장 완료·보존 완료, versioned ArchivePackage layout과 ArchiveCatalog 대조, 안전 여유 용량 admission |
| 작업 공간·직접 실행 | `DEV-006`, `APP-009~010`; `APP-001`(planned) | Storage를 논리 Volume 작업 공간으로 해석하고 PhysicalDevice를 I/O 충돌 키로 분리. 미디어 처리는 CLI와 관리 Runner가 같은 MediaOperation을 직접 사용하며, 모든 영속 업무를 공통 Capability Registry로 실행하는 경계는 아직 운영 조립에 연결되지 않음 |
| 아카이브 작업 공간·증적 | `COL-001~004`, `DSH-001~017`, `DSH-019~053`, `CTL-007~009`, `CFG-016`, `TST-001~002`, `OBS-002~004`; `OBS-001`(planned) | 사람 직접 실행과 Archivist 도구 호출의 공통 업무 문맥, 이력을 보존하는 Agent Session retirement, offline Agent 선택·추가에서 터미널 없는 Host 기동, 작업 도중 이관할 영속 작업과 드라이브 선택의 구조화된 참조, 예약 차감 Worker 자원 상태, Step·Worker·실행 리스·예약과 재시도별 실패·진행 증적을 결합하고 증적 ID 기반 사실과 가설을 분리한 작업 진단, 실패 결과와 후속 작업 인수를 분리한 미해결 관리 작업, 미완료 작업만 둔 현재 작업 탐색과 완료 이력을 보존하는 작업, 장비·에이전트·드라이브 상세와 문제 해결 위치 이동, 최근 작업 범위와 전체 드라이브 inventory를 분리한 안전 표시, ArchiveRun과 독립 Job의 진행 중·시작 대기·직접 확인할 항목·완료된 작업 구분과 새 독립 Job 생성, ArchiveRun 고정 범위·하위 Job·상위 실패 증적 projection과 기존 저장 데이터 복원, Job별 영속 영상 기술정보와 장시간 Step 진행 근거·실패 상세의 지연 펼침, 점진적 폴더 탐색과 범위 잠금, 사람이 읽는 아카이브 결과명·Package 상대경로와 실행을 넘어 유지되는 저장된 결과, ArchiveCatalog 기록 시각, 실행 전 root-relative 예상 결과 위치·파일 구성·용량, 선택 요청 카드 종결, 새 문제 알림과 낡은 화면 잠금, 기존 화면을 직접 대체하는 API 전용 component shell과 asset 재검증, 로그인 사용자 Tray의 Chrome 진입과 Control 독립 자동 시작, 선택 폴더 기반 행사명과 자동 작업 점검의 원인·조치 변화 이력, 조작 화면과 golden 증적. 모든 Capability의 공통 운영 Evidence Sink 연결은 후속 경계 |
| Archivist Host | `LRH-001~008`, `LRH-010~013`, `LRH-016`, `LRH-018~024`, `MCP-001~014`, `CTL-005~006`, `CTL-008~009`, `AGT-016~021`, `CFG-015`; `LRH-009`, `LRH-014~015`, `LRH-017`(planned) | Host 인증·Turn lease·CLI 실행 중 독립 heartbeat·native CLI thread 재개·승인 없는 native 도구·Tool Call·ActionCard, 단계 완료 SYSTEM 재호출·업무 문맥, 정제된 진행 항목, 선택 없는 시스템 전체 현황과 고정 작업 진단·실패 상세·증적 기반 직접 복구·사후 검증 SYSTEM Turn, 새 드라이브의 현재 후보 준비·사람 실행 카드, 선택 범위의 HOLD 검토·단일 분류와 선택·작업 참조의 미고정 조회 MCP 경계 및 Windows 대화형 Host 자동 복구·Codex 로그인 실패 격리·macOS ChatGPT·loopback 자체 LLM 로컬 루프 |

실제 DB transaction과 공유 연결 수명주기, HTTP 재연결은 각각 `PER-001~002`, `NTF-002`의 integration test로 검증한다. 목적지별 Control 저장·복원은 `ARC-007`에서 layout v1~4와 빈 SQLite로 검증한다. 여러 파일의 게시 뒤 결과 보고 전 중단 조정은 `EXE-003`에 속한다. Windows junction 경계는 `ARC-008`의 전용 Windows acceptance test로 검증한다. 장치 lock·eject·format 경계는 `DEV-001~005`로 계획 상태를 유지한다.

## 5. 현재 기준선

- 전체 요구사항 404개
- 구현된 요구사항 363개, 주석 테스트 363개와 1:1 연결
- 행사 분류와 경로 고정은 `ORG-024`, `ORG-029~031`, 실제 MP4의 컷 경계와 전체 디코딩은 `RND-008`, `QCT-006`에서 검증한다.
- 행사 단위 게시·재시작·카탈로그 복구·보존 확정은 `ARC-026~031`, 빈 SQLite 복원은 `ARC-007`에 연결된다. 아키비스트가 선택한 작업에서 읽는 자막과 컷 경계는 `MCP-023`, 대기와 시도별 경과 시간은 `OBS-014`에서 검증한다.
- 추가된 증적 요구사항은 `DEV-017`, `QCT-005`, `EXE-004`, `OBS-013` integration과 `DSP-005` unit이다. Control 상태 전이 저장은 `OBS-012` integration으로 확인한다.
- 구현된 통합 테스트의 전체 목록은 [카탈로그](catalog.json)에서 `status=implemented`, `level=integration`인 항목의 테스트 파일과 함수로 확인한다.
- 구현된 실장비 acceptance 테스트: `ARC-008`, `ARC-014`, `MED-003`, `RND-003`, `AUD-003`, `LRH-010~011`, `LRH-020`, `APP-005`, `APP-007`, `CFG-014~016`
- 계획된 요구사항 41개
- 계획된 unit 테스트: `DEV-001~004`, `AGT-001~015`
- `ARC-031`은 v3·v4 보존 확정의 Worker와 Control 통합 계약이다. 서로 다른 실제 장치의 쓰기·재검증 인수는 `ARC-012`에서 추적한다. [실행 절차](../docs/design/04-data-archive.md#71-담당자와-worker의-실행-경로)
- 계획된 실장비 acceptance 테스트: `ARC-012`, `DEV-005`, `TRN-003`, `WRK-007`, `LRH-009`, `LRH-014~015`, `LRH-017`, `DEV-009`, `DEV-012`, `DEV-015~016`, `TRN-005`, `CFG-012~013`, `ORG-010`
- 계획된 integration 테스트: `APP-001`, `ARC-010`, `EXE-003`, `OBS-001`, `SUM-002`, `DSH-015`

정확한 문구와 테스트 이름은 항상 [`catalog.json`](catalog.json)에서 확인한다. 이 문서에는 변경 시 쉽게 낡는 전체 테스트 목록을 복제하지 않는다.

## 6. 실행

```bash
go run ./cmd/reqcheck
go test ./...
```

요구사항 지문과 주석 테스트를 검증한 결과다.

```text
traceability ok: 404 requirements (363 implemented, 41 planned), 363 one-to-one tests
```

## 7. 새 요구사항 추가 절차

1. 용어집과 이벤트 스토밍에서 명령, 이벤트, 실행자, 대상, 일관성 경계를 확인한다.
2. 소유 설계 문서와 Prefix를 선택한다.
3. 카탈로그에 원자적인 Given / When / Then, 상태와 테스트 수준을 기록한다.
4. Core로 검증할 수 있으면 예정 테스트 파일·함수를 기록하고 같은 ID의 실패 테스트를 작성한다.
5. Adapter를 구현할 때는 실제 filesystem, SQLite, HTTP 같은 경계를 사용하는 실패 테스트를 먼저 작성하고 요구사항에 필요한 최소 동작만 구현한다.
6. Adapter나 실장비가 아직 없으면 테스트를 허위 연결하지 않고 `planned`로 둔다.
7. 테스트 과정에서 기술 제한이나 더 나은 구조가 발견되면 소유 설계와 요구사항을 검토해 고친 뒤 같은 변경에서 테스트도 고친다.
8. 최소 구현 후 `reqcheck`와 전체 테스트를 통과시키고 `implemented`로 전환한다.

파일별 진행과 목적지 트리는 [작업 공간 UX](../docs/design/14-archive-workspace-ux.md)의 `DSH-043`, `DSH-044`, `DSH-055`로 검증한다. `QCT-005`는 오디오가 끝까지 남은 손상 영상의 QC 판정을, `WRK-022`는 실제 FFmpeg의 치명 종료·출력 실패·취소와 SQLite를 다시 연 뒤의 배정 결과를 통합 테스트로 검증한다.

폴더 우선 조회와 검사 진행은 다음 규칙으로 검증한다. 설계의 [작업 단계와 실행 상태](../docs/design/14-archive-workspace-ux.md#폴더-조회와-작업-상태)에서 화면 표시 근거를 확인할 수 있다.

| 요구사항 | 관측할 결과 |
| --- | --- |
| DSH-058 | 다른 조회가 지연되는 동안 폴더 표시, 원본 확인·STT 판별의 화면 전환 |
| DSH-059 | 고정 폴더 수와 현재 검사 시도의 누계, 재시도와 이전 버전 검사 처리 |
| DSH-060 | 작업 이력 조회가 실패해도 관측한 폴더·파일 수 표시 |
| DSH-061 | 자원 대기·일시정지·사용자 조치와 실행 중인 하위 작업의 상태 구분 |
| SPH-005 | 원본 검사 도중 보고한 파일 순번과 완료된 STT 판정 수 |
