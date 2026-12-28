# DynamoDB: the lock table of the target workload, on-demand, with TTL on
# ExpiresAt, point-in-time recovery and tags, and two on-demand tables for
# their indexes. The update step changes the lock table's tags and PITR
# recovery period and adds a global secondary index to each of the other
# tables; TTL is left alone because AWS limits TTL changes to one per hour.

resource "aws_dynamodb_table" "locks" {
  name         = "${var.name_prefix}-locks"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "LockID"

  attribute {
    name = "LockID"
    type = "S"
  }

  ttl {
    attribute_name = "ExpiresAt"
    enabled        = true
  }

  point_in_time_recovery {
    enabled                 = true
    recovery_period_in_days = local.updated ? 14 : 35
  }

  tags = merge(
    { Purpose = "locks" },
    local.updated ? { Stage = "updated" } : {},
  )
}

# An index added to an existing on-demand table has no OnDemandThroughput; an
# answer that carries one plans the index again after every apply
# (dynamodb-local.md 6.1).
resource "aws_dynamodb_table" "jobs" {
  name         = "${var.name_prefix}-jobs"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }

  attribute {
    name = "title"
    type = "S"
  }

  global_secondary_index {
    name            = "ByTitle"
    projection_type = "ALL"

    key_schema {
      attribute_name = "title"
      key_type       = "HASH"
    }
  }

  dynamic "attribute" {
    for_each = local.updated ? ["owner"] : []
    content {
      name = attribute.value
      type = "S"
    }
  }

  dynamic "global_secondary_index" {
    for_each = local.updated ? ["owner"] : []
    content {
      name            = "ByOwner"
      projection_type = "ALL"

      key_schema {
        attribute_name = global_secondary_index.value
        key_type       = "HASH"
      }
    }
  }
}

# The same through the index's own resource, whose apply fails when the
# index reads back with an OnDemandThroughput. The table's own maximums
# must outlive the added index, or they are planned again.
resource "aws_dynamodb_table" "results" {
  name         = "${var.name_prefix}-results"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  on_demand_throughput {
    max_read_request_units  = 5
    max_write_request_units = 6
  }

  attribute {
    name = "id"
    type = "S"
  }
}

resource "aws_dynamodb_global_secondary_index" "results_by_owner" {
  count = local.updated ? 1 : 0

  table_name = aws_dynamodb_table.results.name
  index_name = "ByOwner"

  projection {
    projection_type = "ALL"
  }

  key_schema {
    attribute_name = "owner"
    attribute_type = "S"
    key_type       = "HASH"
  }
}

output "dynamodb_table_arn" {
  value = aws_dynamodb_table.locks.arn
}
