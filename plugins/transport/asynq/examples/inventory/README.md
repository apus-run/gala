# Asynq inventory reservation

Apply [schema.sql](schema.sql) to PostgreSQL and populate `inventory_stock` with the SKU and available quantity. Open a PostgreSQL `*sql.DB` with the application's driver and register this handler with the Gala worker.

```go
if err := inventory.Register(worker, db); err != nil {
    return err
}

_, err := galasynq.Enqueue(ctx, client, inventory.TaskType, inventory.Reservation{
    OrderID:  "order-123",
    SKU:      "sku-456",
    Quantity: 2,
}, nil)
return err
```

A successful reservation deducts stock and records the order in one transaction. Replaying the same order, SKU, and quantity succeeds without a second deduction. Invalid requests, conflicting order data, and unavailable stock return permanent task errors. Database errors remain eligible for Asynq retry.
