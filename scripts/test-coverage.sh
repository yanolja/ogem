#!/bin/bash

# Test Coverage Reporting Script for OGEM
# Runs unit, integration, and end-to-end tests and generates coverage reports.

set -euo pipefail

echo "OGEM Test Coverage Report"
echo "========================="

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m'

# Configuration
COVERAGE_DIR="coverage"
COVERAGE_FILE="$COVERAGE_DIR/coverage.out"
COVERAGE_HTML="$COVERAGE_DIR/coverage.html"
MIN_COVERAGE_THRESHOLD="${MIN_COVERAGE_THRESHOLD:-80}"

mkdir -p "$COVERAGE_DIR"
rm -f "$COVERAGE_DIR"/*.out "$COVERAGE_HTML" "$COVERAGE_DIR/coverage-summary.txt" "$COVERAGE_DIR/package-coverage.txt"

# Floating-point comparison using POSIX awk (returns 0 if $1 >= $2, else 1)
float_gte() {
    awk -v a="$1" -v b="$2" 'BEGIN { exit (a + 0 >= b + 0) ? 0 : 1 }'
}

# Combine individual coverage files into COVERAGE_FILE
combine_coverage() {
    echo -e "${BLUE}Combining coverage files...${NC}"
    echo "mode: atomic" > "$COVERAGE_FILE"

    local found=0
    for coverage_file in "$COVERAGE_DIR"/*.out; do
        if [ "$coverage_file" != "$COVERAGE_FILE" ] && [ -s "$coverage_file" ]; then
            tail -n +2 "$coverage_file" >> "$COVERAGE_FILE"
            found=1
        fi
    done

    if [ "$found" -eq 0 ]; then
        echo -e "${RED}No coverage data files were generated${NC}"
        return 1
    fi

    echo -e "${GREEN}Coverage files combined${NC}"
}

# Generate HTML, text summary, and check threshold
generate_reports() {
    echo -e "${BLUE}Generating coverage reports...${NC}"

    go tool cover -html="$COVERAGE_FILE" -o "$COVERAGE_HTML"
    echo -e "${GREEN}HTML report generated: $COVERAGE_HTML${NC}"

    go tool cover -func="$COVERAGE_FILE" > "$COVERAGE_DIR/coverage-summary.txt"
    echo -e "${GREEN}Text summary generated: $COVERAGE_DIR/coverage-summary.txt${NC}"

    COVERAGE_PERCENT=$(awk '/^total:/ { gsub(/%/, "", $3); print $3 }' "$COVERAGE_DIR/coverage-summary.txt")
    COVERAGE_PERCENT="${COVERAGE_PERCENT:-0.0}"

    echo -e "${BLUE}Overall Coverage: ${COVERAGE_PERCENT}%${NC}"

    if float_gte "$COVERAGE_PERCENT" "$MIN_COVERAGE_THRESHOLD"; then
        echo -e "${GREEN}Coverage threshold met (${COVERAGE_PERCENT}% >= ${MIN_COVERAGE_THRESHOLD}%)${NC}"
        return 0
    else
        echo -e "${RED}Coverage below threshold (${COVERAGE_PERCENT}% < ${MIN_COVERAGE_THRESHOLD}%)${NC}"
        return 1
    fi
}

# Generate per-function coverage breakdown
generate_package_details() {
    echo -e "${BLUE}Generating function-level coverage details...${NC}"

    awk '!/^total:/ { print $1, $3 }' "$COVERAGE_DIR/coverage-summary.txt" | sort -k2 -nr > "$COVERAGE_DIR/package-coverage.txt"

    echo -e "${GREEN}Function Coverage Details:${NC}"
    echo "=========================="

    while IFS= read -r line; do
        [ -z "$line" ] && continue
        package_func=$(awk '{ print $1 }' <<< "$line")
        coverage=$(awk '{ gsub(/%/, "", $2); print $2 }' <<< "$line")

        if float_gte "$coverage" "90"; then
            echo -e "${GREEN}OK   $package_func: ${coverage}%${NC}"
        elif float_gte "$coverage" "70"; then
            echo -e "${YELLOW}WARN $package_func: ${coverage}%${NC}"
        else
            echo -e "${RED}LOW  $package_func: ${coverage}%${NC}"
        fi
    done < "$COVERAGE_DIR/package-coverage.txt"
}

# Run unit tests across all Go packages in the module (excluding live e2e / provider integration dirs)
run_unit_tests() {
    echo -e "${BLUE}Running Unit Tests across ./...${NC}"
    echo "==============================="

    mapfile -t unit_pkgs < <(go list ./... | grep -Ev '/(e2e|tests/providers)(/|$)' || true)
    if [ "${#unit_pkgs[@]}" -eq 0 ]; then
        echo -e "${RED}No unit test packages found${NC}"
        return 1
    fi

    go test -race -coverprofile="$COVERAGE_DIR/unit.out" -covermode=atomic "${unit_pkgs[@]}"
    echo -e "${GREEN}Unit tests passed (${#unit_pkgs[@]} packages)${NC}"
}

# Run provider integration tests (requires provider API keys when OGEM_INTEGRATION_TESTS=true)
run_integration_tests() {
    echo -e "${BLUE}Running Integration Tests${NC}"
    echo "========================="

    export OGEM_INTEGRATION_TESTS=true

    local integration_targets=("./provider/...")
    if [ -d "tests/providers" ]; then
        integration_targets+=("./tests/providers/...")
    fi

    go test -v -race -coverprofile="$COVERAGE_DIR/provider-integration.out" -covermode=atomic "${integration_targets[@]}" -run "TestProviderIntegration|Test.*Integration" || {
        echo -e "${YELLOW}Some provider integration tests failed or were skipped due to missing API keys${NC}"
    }

    unset OGEM_INTEGRATION_TESTS
}

# Run end-to-end tests in ./e2e
run_e2e_tests() {
    echo -e "${BLUE}Running End-to-End Tests${NC}"
    echo "========================"

    if [ ! -d "e2e" ]; then
        echo -e "${YELLOW}No ./e2e directory found, skipping e2e tests${NC}"
        return 0
    fi

    export OGEM_E2E_TESTS=true

    go test -v -race -coverprofile="$COVERAGE_DIR/e2e.out" -covermode=atomic ./e2e/... || {
        echo -e "${YELLOW}Some e2e tests failed or were skipped due to missing API keys${NC}"
    }

    unset OGEM_E2E_TESTS
}

# Validate test presence across key packages
validate_test_quality() {
    echo -e "${BLUE}Validating Test Quality${NC}"
    echo "======================="

    UNIT_TEST_COUNT=$(find . -name "*_test.go" -not -path "./vendor/*" | wc -l)
    echo -e "${GREEN}Test files found: $UNIT_TEST_COUNT${NC}"

    TEST_FUNC_COUNT=$({ grep -rh "^func Test" . --include="*_test.go" || true; } | wc -l)
    echo -e "${GREEN}Test functions found: $TEST_FUNC_COUNT${NC}"

    BENCH_COUNT=$({ grep -rh "^func Benchmark" . --include="*_test.go" || true; } | wc -l)
    echo -e "${GREEN}Benchmark tests found: $BENCH_COUNT${NC}"

    EXAMPLE_COUNT=$({ grep -rh "^func Example" . --include="*_test.go" || true; } | wc -l)
    echo -e "${GREEN}Example tests found: $EXAMPLE_COUNT${NC}"

    for package in "auth" "cache" "config" "cost" "files" "monitoring" "openai" "provider" "routing" "security" "server" "state" "tenancy"; do
        if [ -d "$package" ]; then
            pkg_test_count=$(find "$package" -name "*_test.go" | wc -l)
            if [ "$pkg_test_count" -eq 0 ]; then
                echo -e "${RED}No tests found for package: $package${NC}"
            else
                echo -e "${GREEN}Package $package has $pkg_test_count test file(s)${NC}"
            fi
        fi
    done
}

# Generate coverage badge URL
generate_coverage_badge() {
    local coverage_percent=$1
    local badge_color="red"

    if float_gte "$coverage_percent" "90"; then
        badge_color="brightgreen"
    elif float_gte "$coverage_percent" "80"; then
        badge_color="green"
    elif float_gte "$coverage_percent" "70"; then
        badge_color="yellow"
    fi

    BADGE_URL="https://img.shields.io/badge/coverage-${coverage_percent}%25-${badge_color}"
    echo "Coverage Badge URL: $BADGE_URL" > "$COVERAGE_DIR/badge.txt"
    echo -e "${GREEN}Coverage badge URL saved to $COVERAGE_DIR/badge.txt${NC}"
}

main() {
    echo -e "${BLUE}Starting comprehensive test coverage analysis...${NC}"

    if ! command -v go &> /dev/null; then
        echo -e "${RED}Go is not installed or not in PATH${NC}"
        exit 1
    fi

    validate_test_quality
    run_unit_tests
    run_integration_tests
    run_e2e_tests
    combine_coverage

    if generate_reports; then
        COVERAGE_PERCENT=$(awk '/^total:/ { gsub(/%/, "", $3); print $3 }' "$COVERAGE_DIR/coverage-summary.txt")
        generate_package_details
        generate_coverage_badge "$COVERAGE_PERCENT"

        echo -e "\n${GREEN}Test Coverage Analysis Complete!${NC}"
        echo -e "${GREEN}Total Coverage: ${COVERAGE_PERCENT}%${NC}"
        echo -e "${GREEN}HTML Report: $COVERAGE_HTML${NC}"
        exit 0
    else
        echo -e "\n${RED}Coverage threshold not met (minimum: ${MIN_COVERAGE_THRESHOLD}%)${NC}"
        exit 1
    fi
}

case "${1:-}" in
    "unit")
        echo -e "${BLUE}Running unit tests only...${NC}"
        run_unit_tests
        combine_coverage
        generate_reports
        ;;
    "integration")
        echo -e "${BLUE}Running integration tests only...${NC}"
        run_integration_tests
        combine_coverage
        generate_reports
        ;;
    "e2e")
        echo -e "${BLUE}Running e2e tests only...${NC}"
        run_e2e_tests
        combine_coverage
        generate_reports
        ;;
    "quality")
        echo -e "${BLUE}Validating test quality only...${NC}"
        validate_test_quality
        ;;
    *)
        main
        ;;
esac
