-- A small shop that keeps its rules in the application, not in the schema.
-- learn_test.go lists the rules hidden in this data.
SELECT setseed(0.42);

CREATE TABLE customers (
  id bigint PRIMARY KEY, name text NOT NULL, email text, phone text, city text, country text, joined_at timestamptz NOT NULL);
CREATE TABLE products (
  id bigint PRIMARY KEY, name text NOT NULL, price numeric(10,2), stock int, weight_g int);
CREATE TABLE orders (
  id bigint PRIMARY KEY, customer_id bigint, status text, total numeric(10,2),
  placed_at timestamptz NOT NULL, shipped_at timestamptz, note text);
CREATE TABLE order_items (
  id bigint PRIMARY KEY, order_id bigint, product_id bigint, quantity int, unit_price numeric(10,2), line_total numeric(10,2));
CREATE TABLE payments (
  id bigint PRIMARY KEY, order_id bigint, amount numeric(10,2), method text, paid_at timestamptz);

INSERT INTO customers
SELECT i, 'Customer ' || i, 'c' || i || '@example.com',
  CASE WHEN random() < 0.7 THEN '98' || lpad((random() * 99999999)::int::text, 8, '0') END,
  (ARRAY['Kolkata','Mumbai','Delhi','Pune','Chennai'])[1 + floor(random() * 5)::int], 'India',
  timestamptz '2024-01-01' + random() * interval '300 days'
FROM generate_series(1, 800) i;

INSERT INTO products
SELECT i, 'Product ' || i, round((50 + random() * 1950)::numeric, 2), floor(random() * 200)::int, 100 + floor(random() * 900)::int
FROM generate_series(1, 120) i;

INSERT INTO orders
SELECT i, 1 + floor(random() * 800)::int, (ARRAY['pending','paid','shipped','delivered','cancelled'])[1 + floor(random() * 5)::int], 0,
  timestamptz '2025-01-01' + random() * interval '500 days', NULL, CASE WHEN random() < 0.1 THEN 'Leave at the door' END
FROM generate_series(1, 5000) i;
UPDATE orders SET shipped_at = placed_at + interval '2 hours' + random() * interval '5 days' WHERE status IN ('shipped', 'delivered');

INSERT INTO order_items
SELECT row_number() OVER (), o.id, p.id, 1 + floor(random() * 4)::int, p.price, 0
FROM orders o CROSS JOIN LATERAL generate_series(1, 1 + (o.id * 7 % 4)::int) n
JOIN products p ON p.id = 1 + (o.id * 31 + n * 17) % 120;
CREATE INDEX ON order_items (order_id);
UPDATE order_items SET line_total = quantity * unit_price;
UPDATE orders o SET total = (SELECT sum(line_total) FROM order_items i WHERE i.order_id = o.id);

INSERT INTO payments
SELECT row_number() OVER (), id, total, (ARRAY['upi','card','cash'])[1 + floor(random() * 3)::int], placed_at + random() * interval '1 hour'
FROM orders WHERE status IN ('paid', 'shipped', 'delivered');

CREATE INDEX ON payments (order_id);
ANALYZE;
