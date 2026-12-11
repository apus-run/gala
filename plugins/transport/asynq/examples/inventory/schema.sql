CREATE TABLE inventory_stock (
    sku varchar(128) PRIMARY KEY,
    available bigint NOT NULL CHECK (available >= 0)
);

CREATE TABLE inventory_reservations (
    order_id varchar(128) PRIMARY KEY,
    sku varchar(128) NOT NULL REFERENCES inventory_stock (sku) DEFERRABLE INITIALLY DEFERRED,
    quantity integer NOT NULL CHECK (quantity > 0)
);
