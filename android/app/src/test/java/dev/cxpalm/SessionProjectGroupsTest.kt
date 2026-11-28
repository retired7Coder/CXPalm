package dev.cxpalm

import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

class SessionProjectGroupsTest {
    @Test fun collapseKeepsHeadersCountsAndIndependentGroupsAcrossRefresh() {
        fun row(id: String, project: String?, unread: Boolean=false)=JSONObject().put("id",id)
            .apply {if(project!=null)put("projectId",project)}.put("unread",unread)
        val rows=listOf(row("one","p",true),row("two","p"),row("three",null),row("four",""),row("five","q",true))
        val groups=sessionProjectGroups(rows,true,false,false,setOf("p","none"))
        assertEquals(listOf("p","none","q"),groups.map {it.id})
        assertEquals(listOf(2,2,1),groups.map {it.count})
        assertTrue(groups[0].collapsed);assertTrue(groups[1].collapsed)
        assertTrue(groups[0].rows.isEmpty());assertTrue(groups[1].rows.isEmpty())
        assertEquals("five",groups[2].rows.single().getString("id"))
        val refreshed=sessionProjectGroups(rows+row("six","p"),true,false,false,setOf("p","none"))
        assertEquals(3,refreshed[0].count);assertTrue(refreshed[0].rows.isEmpty())
        assertEquals(5,sessionProjectGroups(rows,false,false,false,setOf("p","none")).single().rows.size)
        val unread=sessionProjectGroups(rows,true,true,false,emptySet())
        assertEquals(listOf("one","five"),unread.flatMap {it.rows}.map {it.getString("id")})
        assertEquals(5,sessionProjectGroups(rows,true,true,true,emptySet()).sumOf {it.count})
        assertTrue(sessionProjectGroups(emptyList(),true,false,false,setOf("none")).isEmpty())
    }
}
