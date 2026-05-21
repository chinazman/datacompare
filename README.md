# datacompare

Go 数据库表数据比对工具。适用于两个库表结构一致的场景，通过 YAML 配置表名、主键、包含字段或排除字段，按主键分批比较，并输出 Excel。

## 功能

- 支持 MySQL、PostgreSQL、SQL Server。
- 每张表一个 Excel sheet。
- 当前版本按单字段主键比对，暂不处理联合主键。
- 支持 `include_fields` 或 `exclude_fields`。
- 支持 `where` 过滤条件。
- 支持 `batch_size` 分批处理，避免大表一次性进入内存。
- 每处理一批都会在控制台打印进度。
- Excel 输出为上下两行对照格式，不一致字段两边都标红。
- 支持目标库缺失、源库缺失检查。

## 输出格式

示例：`users` 表主键为 `id`，比较字段为 `name`、`sex`、`age`。

| 数据来源 | id | name | sex | age | 比对结果 |
|---|---:|---|---|---:|---|
| 源库 | 1001 | 张三 | 男 | 28 | 不一致 |
| 目标库 | 1001 | 张三 | 女 | 28 | 不一致 |
| 源库 | 1002 | 李四 | 男 | 31 | 一致 |
| 目标库 | 1002 | 李四 | 男 | 31 | 一致 |

如果 `sex` 不一致，源库的 `男` 和目标库的 `女` 两个单元格都会标红。

## 使用

```powershell
copy config.example.yaml config.yaml
# 修改 config.yaml 中的数据库连接和表配置
.\datacompare.exe -config config.yaml
```

源码运行：

```powershell
go run . -config config.yaml
```

重新编译：

```powershell
go build -o datacompare.exe .
```

## 配置示例

```yaml
source:
  driver: mysql
  dsn: "user:password@tcp(127.0.0.1:3306)/db_source?charset=utf8mb4&parseTime=true&loc=Local"

target:
  driver: mysql
  dsn: "user:password@tcp(127.0.0.1:3306)/db_target?charset=utf8mb4&parseTime=true&loc=Local"

output: "compare_result.xlsx"
only_differences: true

tables:
  - name: users
    sheet: 用户
    primary_key: id
    batch_size: 5000
    include_fields: []
    exclude_fields: [created_at, updated_at]
    where: ""
```

字段选择规则：

- `include_fields` 不为空时，只比较这些字段。
- `include_fields` 为空时，自动读取表字段，再排除 `exclude_fields`。
- `primary_key` 会自动加入查询字段，不需要重复配置。

## 大数据处理方式

程序不会一次性加载整张表。处理流程是：

1. 从源库按主键升序读取一批数据。
2. 用这一批主键去目标库查询对应数据。
3. 在内存里只比较当前批次。
4. 比对结果立即流式写入 Excel。
5. 源库扫描完成后，再从目标库反向分批扫描，检查源库缺失的数据。

控制台会输出类似进度：

```text
[users] 源库扫描完成 5000/120000 行，4.17%，累计差异记录 23 条，最后主键=5000
[users] 反向检查完成 5000/120000 行，4.17%，累计差异记录 24 条，最后主键=5000
```

## DSN 示例

MySQL：

```yaml
driver: mysql
dsn: "user:password@tcp(127.0.0.1:3306)/dbname?charset=utf8mb4&parseTime=true&loc=Local"
```

PostgreSQL：

```yaml
driver: postgres
dsn: "host=127.0.0.1 port=5432 user=user password=password dbname=dbname sslmode=disable"
```

SQL Server：

```yaml
driver: sqlserver
dsn: "sqlserver://user:password@127.0.0.1:1433?database=dbname"
```

## 注意事项

- 主键字段必须有索引。
- 当前分页方式依赖 `primary_key > last_primary_key`，适合数字、字符串、时间等可排序单字段主键。
- `where` 条件会同时用于源库和目标库。
- `batch_size` 可以按表大小和数据库性能调整，常用范围是 `2000` 到 `10000`。
