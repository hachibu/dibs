#!/usr/bin/env bash
# A stand-in for a project's test suite. It resets the shared dev database, seeds a row,
# then checks the row is still there. Two copies running at once wipe each other's data.
name=${1:?usage: test.sh NAME}
db=${DEMO_DB:?set DEMO_DB to a sqlite file}
q() { sqlite3 -cmd ".timeout 3000" "$db" "$1"; }

echo "  resetting the dev database..."
q "DROP TABLE IF EXISTS users; CREATE TABLE users(name TEXT);"
sleep 0.7
echo "  seeding test data..."
q "INSERT INTO users VALUES ('$name');"
sleep 1.3
echo "  running tests..."
found=$(q "SELECT count(*) FROM users WHERE name='$name';" 2>&1)
if [ "$found" = 1 ]; then
  printf '  \033[1;32m✓ tests passed\033[0m\n'
else
  printf '  \033[1;31m✗ FAILED: my test data vanished\033[0m\n'
  exit 1
fi
