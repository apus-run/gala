CREATE TABLE orders (
    id TEXT PRIMARY KEY,
    order_no TEXT NOT NULL UNIQUE,
    user_id TEXT NOT NULL,
    total_amount TEXT NOT NULL,
    meta TEXT,
    created_at DATETIME NOT NULL
);

CREATE TABLE order_items (
    id TEXT PRIMARY KEY,
    order_id TEXT NOT NULL,
    sku_id TEXT NOT NULL,
    quantity INTEGER NOT NULL,
    unit_price TEXT NOT NULL
);

CREATE TABLE sku_inventory (
    sku_id TEXT PRIMARY KEY,
    stock INTEGER NOT NULL,
    updated_at DATETIME NOT NULL
);

CREATE TABLE user_accounts (
    user_id TEXT PRIMARY KEY,
    points INTEGER NOT NULL,
    tier TEXT NOT NULL,
    updated_at DATETIME NOT NULL
);
