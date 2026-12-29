# ERD Dockbench

Diagram ini mendokumentasikan skema yang dipakai prototipe lokal. Sumbernya adalah [migrasi 001](../backend/migrations/001.sql). Redis menyimpan sesi dan berada di luar skema relasional.

```mermaid
erDiagram
    USERS ||--o{ TOPUPS : owns
    USERS ||--o{ LEDGER : owns
    USERS ||--o{ AI_REQUESTS : owns
    USERS ||--o{ DEPLOYMENTS : owns

    USERS {
        text id PK
        text email UK
        bytea password_hash
        bigint balance
    }
    TOPUPS {
        text id PK
        text user_id FK
        integer amount
        text status
    }
    AI_REQUESTS {
        text id PK
        text user_id FK
        text status
        timestamptz created_at
    }
    LEDGER {
        text id PK
        text user_id FK
        text kind
        text reference_id
        integer delta
        timestamptz created_at
    }
    DEPLOYMENTS {
        text id PK
        text user_id FK
        text name
        text status
        timestamptz created_at
        text error
    }
```

| Invarian | Penerapan |
| --- | --- |
| Kepemilikan | Semua tabel domain merujuk ke `users.id`. Handler membaca riwayat, checkout dan deployment dengan ID pemilik dari sesi. |
| Saldo | `users.balance` menyimpan kredit integer. Basis data menolak saldo negatif. Debit AI memperbarui saldo hanya jika masih ada kredit. |
| Konfirmasi top-up | Transaksi PostgreSQL mengunci baris checkout, memeriksa status, mengkredit saldo, dan menulis jurnal saat konfirmasi pertama. |
| Tagihan dan refund AI | Satu reservasi mendebit satu kredit. Respons provider menyelesaikan reservasi. Kegagalan mengembalikan kredit melalui transisi ke `refunded`. |
| Referensi jurnal | `ledger.reference_id` adalah referensi aplikasi ke checkout atau AI request sesuai `kind`. Batas unik mencakup pasangan `(kind, reference_id)`. |
| Sesi | Redis menyimpan token acak menuju ID pengguna selama 24 jam. Browser memegang token melalui cookie HttpOnly. Logout menghapus sesi Redis. |
| Deployments | Tabel siap mencatat status dan pemilik. Runtime Docker belum diaktifkan pada tahap lokal. |

`schema_migrations` menyimpan versi migrasi yang sudah diterapkan oleh backend.
