#!/bin/sh
# The smallest web server that can talk to Postgres: busybox nc, one page.
psql --quiet --command "create table if not exists orders (id serial, placed timestamptz default now())"
exec nc -lk -p 3000 -e /page.sh
