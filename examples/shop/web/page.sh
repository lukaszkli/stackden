#!/bin/sh
# GET / shows the number of orders, POST /order adds one.
read -r method path _
if [ "$method $path" = "POST /order" ]; then
  psql --quiet --command "insert into orders default values"
fi
body="orders: $(psql --tuples-only --no-align --command 'select count(*) from orders')"
printf 'HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s\n' "$((${#body} + 1))" "$body"
