# shop

A web app on port 3000 and a Postgres on port 5432. It exists to try stackden with two copies side by side:

```
cp -r shop shop-2
(cd shop && stackden up)
(cd shop-2 && stackden up)
stackden ls
```

Place an order in one of them and compare:

```
curl -X POST localhost:3000/order
```
