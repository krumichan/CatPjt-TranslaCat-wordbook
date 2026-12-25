# TranslaCat Wordbook

개인 단어장의 저장, 목록, 복습, 삭제를 처리합니다. 소유권과 멱등성은 전용 DB, 사용자 세션은 Core HTTP 계약을 사용합니다.

- 기술 스택 Go · Gin · MySQL

## 로컬 실행

```sh
go test -mod=readonly ./...
go run -mod=readonly .
```

격리 DB에 `migrations/0001_wordbook.sql`을 적용하고 `WORDBOOK_MYSQL_DSN`, `TRANSLACAT_SESSION_URL`, `WORDBOOK_LISTEN_ADDR`와 단어장 전용 키를 공급합니다. 개발·검증에는 합성 데이터와 전용 자격을 사용합니다.

## 조회와 탈퇴

목록·단건 GET은 `REPEATABLE READ` 트랜잭션 안에서 탈퇴 여부와 해당 소유자의 항목을 일반 SELECT로 읽습니다. 이관된 항목에 소유자 상태 행이 없어도 조회 중 행을 만들지 않습니다. 탈퇴 확정 전에 스냅샷을 얻은 요청은 이전 데이터를 반환할 수 있습니다. 확정 후 시작한 요청은 거절합니다. 쓰기와 탈퇴 시 기존 `READ COMMITTED` 및 소유자 행 잠금을 유지합니다. 스키마 변경은 없습니다.

`TestSnapshotMySQL`은 공용 검증 작업의 격리된 `wordbook_fixture`에만 `VERIFY_WORDBOOK_DSN`을 지정하여 실행합니다. 이 변수를 생략하면 해당 통합 검사는 건너뜁니다.

## 검증 상태

맥미니에서 캡처 연동, 동시 재접수, 개별 복습·삭제와 계정 삭제를 확인했습니다. 도쿄 운영 이전은 Linux amd64 12GB와 실제 공급자·저장소 검증을 통과한 뒤 진행합니다.

[TranslaCat 공통 문서](https://github.com/KrumiChan/CatPjt-TranslaCat-docs)
