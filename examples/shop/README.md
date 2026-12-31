# shop

A web app on port 3000 and a Postgres on port 5432. It exists to try stackden with two copies side by side:

```
cp -r shop shop-2
(cd shop && stackden up)
(cd shop-2 && stackden up)
stackden ls
```

The first one has port 3000 on your machine, and `stackden up` has printed the address of the second. Place an order in one
and compare:

```
curl -X POST localhost:3000/order                      # the first copy: 1 order
(cd shop-2 && stackden exec curl -s localhost:3000)    # the second copy: still 0
```

Delete both again with `stackden rm --purge shop shop-2`.
