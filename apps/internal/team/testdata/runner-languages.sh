#!/bin/sh
set -eu

work="$TMPDIR/languages"
mkdir "$work"
cd "$work"

printf 'TMPDIR=%s\n' "$TMPDIR"
go version
go env GOCACHE GOMODCACHE
mkdir go
cat > go/go.mod <<'MOD'
module example.com/cv-languages
go 1.23.0

require github.com/google/uuid v1.6.0
MOD
cat > go/main.go <<'GO'
package main

import (
    "fmt"
    "github.com/google/uuid"
)

func main() { fmt.Println("go-ok", uuid.Nil) }
GO
(
    cd go
    go mod download github.com/google/uuid
    result=$(go run .)
    test "$result" = "go-ok 00000000-0000-0000-0000-000000000000"
    printf '%s\n' "$result"
)

node --version
npm --version
npm config get cache
mkdir typescript
cat > typescript/package.json <<'JSON'
{"private":true,"devDependencies":{"typescript":"5.9.3"}}
JSON
cat > typescript/main.ts <<'TS'
const result: string = "typescript-ok";
console.log(result);
TS
(
    cd typescript
    npm install --no-audit --no-fund --ignore-scripts --no-package-lock
    ./node_modules/.bin/tsc --version
    ./node_modules/.bin/tsc main.ts
    result=$(node main.js)
    test "$result" = typescript-ok
    printf '%s\n' "$result"
)

mkdir -p java/.mvn/wrapper java/src/main/java
(
    cd java
    # Stage the released bin Wrapper. The wrapper itself installs Maven.
    curl -fsSL --max-time 60 -o wrapper.zip \
        https://repo.maven.apache.org/maven2/org/apache/maven/wrapper/maven-wrapper-distribution/3.3.4/maven-wrapper-distribution-3.3.4-bin.zip
    unzip -q wrapper.zip mvnw .mvn/wrapper/maven-wrapper.jar
    chmod +x mvnw
    grep 'Apache Maven Wrapper startup' mvnw
    cat > .mvn/wrapper/maven-wrapper.properties <<'PROPERTIES'
distributionUrl=https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.11/apache-maven-3.9.11-bin.zip
PROPERTIES
    cat > pom.xml <<'POM'
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>example.com</groupId>
  <artifactId>cv-languages</artifactId>
  <version>1.0</version>
  <properties><maven.compiler.release>17</maven.compiler.release></properties>
  <dependencies>
    <dependency>
      <groupId>com.google.code.gson</groupId>
      <artifactId>gson</artifactId>
      <version>2.13.2</version>
    </dependency>
  </dependencies>
</project>
POM
    cat > src/main/java/Main.java <<'JAVA'
import com.google.gson.Gson;

class Main {
    public static void main(String[] args) {
        System.out.println(new Gson().toJson("java-ok"));
    }
}
JAVA
    ./mvnw --version
    ./mvnw -B -q compile
    gson="$TMPDIR/maven-repo/com/google/code/gson/gson/2.13.2/gson-2.13.2.jar"
    result=$(java -cp "target/classes:$gson" Main)
    test "$result" = '"java-ok"'
    printf '%s\n' "$result"
)
