
## Eviction policy
`volatile-lru`：只淘汰设置了 TTL 的 Key 中最近最少使用的。没有 TTL 的 Key 不会被淘汰。   
`allkeys-lru`：淘汰所有 Key 中最近最少使用的，无论是否设置了 TTL。 
