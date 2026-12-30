#!/bin/sh
# Build the baseline x86-64 DuckDB archive in the portable Docker stage.
set -eu

# Match the revision and extension loader pinned by the Go module.
module=go.duckdb.org/libduckdb/linux-amd64
go mod download "$module"
lib=$(go list -m -f '{{.Dir}}' "$module")
version=$(sed -n 's/.*"duckdb_version": "\([^"]*\)".*/\1/p' "$lib/provenance.json")
commit=$(sed -n 's/.*"source": "\([^"]*\)".*/\1/p' "$lib/provenance.json")

git clone --depth 1 --branch "$version" https://github.com/duckdb/duckdb.git /duckdb
test "$(git -C /duckdb rev-parse HEAD)" = "$commit"

cmake -S /duckdb -B /build -G Ninja -DCMAKE_BUILD_TYPE=Release \
    -DDUCKDB_EXPLICIT_VERSION="$version" -DDUCKDB_OPTIMIZATION_PROFILE=NONE \
    -DBUILD_SHELL=OFF -DBUILD_UNITTESTS=OFF \
    -DBUILD_EXTENSIONS='parquet;json;icu;autocomplete;tpcds;tpch'
cd /build
cmake --build . --parallel "$DUCKDB_BUILD_JOBS" --target \
    duckdb_static duckdb_httplib duckdb_loadable_extensions core_functions_extension \
    parquet_extension json_extension icu_extension autocomplete_extension tpcds_extension tpch_extension

# Bundle the loader, DuckDB and its extensions for duckdb_use_static_lib.
cc -O2 -c "$lib/static_extension_loader.c" -o loader.o
{
    echo 'CREATE libduckdb_bundle.a'
    echo 'ADDMOD loader.o'
    echo 'ADDLIB src/libduckdb_static.a'
    echo 'ADDLIB src/main/http/libduckdb_httplib.a'
    echo 'ADDLIB src/main/extension/libduckdb_loadable_extensions.a'
    find extension -name 'lib*_extension.a' -printf 'ADDLIB %p\n'
    echo SAVE
    echo END
} | ar -M
